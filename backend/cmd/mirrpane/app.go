package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"

	"github.com/Miku0139oao/MirrPane/backend/internal/adb"
	"github.com/Miku0139oao/MirrPane/backend/internal/airplayd"
	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/Miku0139oao/MirrPane/backend/internal/updatecheck"
	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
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
	// the receiver API when NowPlaying.ArtworkID changes. UI-thread only.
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

// resolutionPresets lists the display sizes offered in settings.
var resolutionPresets = map[string][2]int{
	"1280x720":  {1280, 720},
	"1920x1080": {1920, 1080},
	"2560x1440": {2560, 1440},
	"3840x2160": {3840, 2160},
}

var resolutionOrder = []string{"1280x720", "1920x1080", "2560x1440", "3840x2160"}

func newMirrPaneApp(installDir string, frameSrc FrameSource, demo bool) *mirrpaneApp {
	prefs := LoadUIPrefs(installDir)
	a := &mirrpaneApp{
		installDir:  installDir,
		frameSrc:    frameSrc,
		bitmap:      ui.NewBitmap(opaqueBlank()),
		theme:       mirrpaneTheme(false),
		prefs:       prefs,
		demo:        demo,
		snap:        Snapshot{Phase: PhaseBooting, Message: "正在啟動接收器…"},
		prefChanges: make(chan prefChange, 1),
	}
	a.sidecar = NewSidecar(installDir, a.onSidecarSnapshot)
	a.androidAddress = prefs.AndroidLastAddress
	a.androidAddressAuto = prefs.AndroidLastAddress
	a.hudVisible.Store(prefs.ShowHud)
	a.updateCheckOn.Store(prefs.CheckUpdates)
	a.inputWake = make(chan struct{}, 1)
	a.workers.Add(2)
	go a.writePreferences()
	go a.writeAndroidInput()
	return a
}

// writeAndroidInput drains forwarded input onto the receiver's API. Pointer
// moves are coalesced to the newest queued position, so a burst (a UI stall or
// a high-rate mouse) reaches the device at once instead of sending every
// intermediate point over HTTP; down, up, key, scroll and other non-move
// events are never dropped. The UI thread never blocks on the receiver.
func (a *mirrpaneApp) writeAndroidInput() {
	defer a.workers.Done()
	for {
		in, ok := a.popAndroidInput()
		if !ok {
			return
		}
		a.sendAndroidInput(in)
	}
}

// popAndroidInput waits for and returns the next queued event, collapsing a
// consecutive run of touch moves into the newest one. It returns false once
// the queue is closed and drained.
func (a *mirrpaneApp) popAndroidInput() (AndroidInput, bool) {
	for {
		a.inputMu.Lock()
		if len(a.inputQ) > 0 {
			in := a.inputQ[0]
			a.inputQ[0] = AndroidInput{}
			a.inputQ = a.inputQ[1:]
			if isAndroidTouchMove(in) {
				for len(a.inputQ) > 0 && isAndroidTouchMove(a.inputQ[0]) {
					in = a.inputQ[0]
					a.inputQ[0] = AndroidInput{}
					a.inputQ = a.inputQ[1:]
				}
			}
			if len(a.inputQ) == 0 {
				a.inputQ = a.inputQ[:0]
			}
			a.inputMu.Unlock()
			return in, true
		}
		closed := a.inputClosed
		a.inputMu.Unlock()
		if closed {
			return AndroidInput{}, false
		}
		<-a.inputWake
	}
}

func (a *mirrpaneApp) notifyAndroidInput() {
	select {
	case a.inputWake <- struct{}{}:
	default:
	}
}

func (a *mirrpaneApp) sendAndroidInput(in AndroidInput) {
	if err := a.sidecar.AndroidInput(in); err != nil && !a.closed.Load() {
		// Input errors are transient (session ended); the polled state is
		// the source of truth, so they do not become toasts per event.
	}
}

// isAndroidTouchMove reports whether in is a touch drag position, the only
// input kind that can be coalesced with its neighbours.
func isAndroidTouchMove(in AndroidInput) bool {
	return in.Kind == "touch" && in.Action == "move"
}

// forwardInput queues one input message for the Android session. A touch move
// replaces the previous queued move so drags stay bounded; all other events are
// always kept in order (coalescing only moves after the fact).
func (a *mirrpaneApp) forwardInput(in AndroidInput) {
	if a.closed.Load() || a.demo {
		return
	}
	a.inputMu.Lock()
	if a.inputClosed {
		a.inputMu.Unlock()
		return
	}
	if isAndroidTouchMove(in) && len(a.inputQ) > 0 && isAndroidTouchMove(a.inputQ[len(a.inputQ)-1]) {
		a.inputQ[len(a.inputQ)-1] = in
	} else {
		a.inputQ = append(a.inputQ, in)
	}
	a.inputMu.Unlock()
	a.notifyAndroidInput()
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
		st.Name = "鏡屏"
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
			st.Name = "鏡屏 (Demo 預覽)"
			st.Sender = "Demo 訊號源"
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
	if !a.demo {
		go func() {
			switch detectOBSPluginState(a.obsPluginBundledPath()) {
			case obsPluginOutdated, obsPluginIncompatible:
				a.dispatchUI(func() {
					if a.pendingToast == "" {
						a.pendingToast = "OBS 外掛有新版本，請到「設定 → 錄影與 OBS」更新"
					}
				})
			}
		}()
	}
}

// applyAppearance selects the palette for dark, rebuilds the theme from it and
// repaints the native caption. Runs on the UI thread.
func (a *mirrpaneApp) applyAppearance(dark bool) {
	a.darkMode = dark
	if dark {
		useDarkPalette()
	} else {
		useLightPalette()
	}
	a.theme = mirrpaneTheme(dark)
	a.repaintTitleBar()
	if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
		win.Invalidate()
	}
}

// resolveDark maps an 外觀 preference onto the appearance to draw: an explicit
// light or dark wins, anything else follows the desktop.
func resolveDark(preference string, systemDark bool) bool {
	switch preference {
	case "light":
		return false
	case "dark":
		return true
	}
	return systemDark
}

// appearanceDark resolves the saved preference against the desktop appearance.
// Real builds force mygo's theme source from the same preference, so the
// desktop value they report is already resolved; demo builds run no
// Theme.SetSource and must resolve locally, or attachWindow would stomp the
// saved choice with the desktop's.
func (a *mirrpaneApp) appearanceDark() bool {
	return resolveDark(a.prefs.Appearance, mygo.Theme.IsDark())
}

// watchAppearance keeps the palette in step with the desktop's light/dark
// setting for the whole run.
func (a *mirrpaneApp) watchAppearance() {
	mygo.Theme.OnUpdated(func() {
		a.dispatchUI(func() { a.applyAppearance(a.appearanceDark()) })
	})
}

// setAppearanceSource applies the 外觀 preference: an explicit light or dark
// forces mygo's appearance, anything else follows the desktop. Demo builds run
// no mygo app to consult, so the preference resolves locally there.
func (a *mirrpaneApp) setAppearanceSource(source string) {
	if a.demo {
		// Before the window exists there is no mygo runtime to ask, and
		// Theme.IsDark would block; the explicit values seed the palette here,
		// system defaults light until attachWindow resolves it once the runtime
		// is alive (and once a window exists, system queries IsDark directly).
		switch source {
		case "light":
			a.applyAppearance(false)
		case "dark":
			a.applyAppearance(true)
		default:
			dark := false
			if a.uiWindow() != nil {
				dark = mygo.Theme.IsDark()
			}
			a.applyAppearance(dark)
		}
		return
	}
	mygo.Theme.SetSource(mygo.ThemeSource(source))
	// Not every backend reports its own change; settling from IsDark keeps the
	// frame correct even when OnUpdated stays quiet.
	a.applyAppearance(mygo.Theme.IsDark())
}

// repaintTitleBar paints the native caption from the active palette, as
// 0x00BBGGRR words.
func (a *mirrpaneApp) repaintTitleBar() {
	if a.darkMode {
		applyTitleBarColors(0x0E1316, 0xD9E7ED, true) // #16130E on #EDE7D9
	} else {
		applyTitleBarColors(0xE7EFF2, 0x1A1F22, false) // #F2EFE7 on #221F1A
	}
}

func (a *mirrpaneApp) shutdown() {
	if a.closed.Swap(true) {
		return
	}
	a.stopControlServer()
	a.closeProjectorWindow()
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
		a.Bytes == b.Bytes &&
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

func roundWhole(v float64) int64  { return int64(math.Round(v)) }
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
		return "新裝置配對請求：" + nonEmpty(curPending.Label, nonEmpty(curPending.Remote, "未知裝置")) + "，等待核准"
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
		return "已連線：" + sender
	case PhaseInterrupted:
		return "串流中斷"
	case PhaseFailed:
		if snap.Runtime {
			return "接收器中斷：" + nonEmpty(snap.Error, "未知錯誤")
		}
		return "接收器啟動失敗：" + nonEmpty(snap.Error, "未知錯誤")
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
		label := nonEmpty(pending.Label, "未知裝置")
		a.notifyDesktop("mirrpane-approval", "有裝置要求連線",
			label+"（"+shortFingerprint(pending.Fingerprint)+"）", func() {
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
			a.pendingToast = "正在轉換為 MP4…"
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
				a.pendingToast = "此裝置無法擷取系統音訊（需 Android 11 以上），畫面鏡像不受影響"
			}
		case "error":
			if snap.State.Android.Error != "" && (prevAndroid == nil || prevAndroid.Phase != "error" || prevAndroid.Error != snap.State.Android.Error) {
				a.androidConnectErr = snap.State.Android.Error
				if snap.State.Android.Serial != "" {
					a.androidConnectSerial = snap.State.Android.Serial
				}
				title := "Android 鏡像中斷"
				if prevAndroid == nil || prevAndroid.Phase == "connecting" {
					title = "Android 連線失敗"
				}
				a.notifyDesktop("mirrpane-android", title, snap.State.Android.Error, func() {
					a.showMainWindow()
					a.openAndroid()
				})
			}
			if prevAndroid != nil && prevAndroid.Phase == "connecting" {
				a.pendingToast = "Android 連線失敗：" + snap.State.Android.Error
			} else if prevAndroid != nil && prevAndroid.Phase == "live" {
				// The session ended on its own mid-stream; the receiver's
				// message already names the failure ("Android 串流結束：…").
				a.pendingToast = snap.State.Android.Error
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
	}
	a.updateTray()
}

// syncRecordQuality tells the receiver the configured recording quality so
// its warm H.264 encoder is pre-opened at that quality; best effort, since
// /api/record/start still carries the quality. UI thread only.
func (a *mirrpaneApp) syncRecordQuality() {
	if a.demo || a.closed.Load() {
		return
	}
	quality := a.prefs.RecordQuality
	go func() {
		_ = a.sidecar.SetRecordQuality(quality)
	}()
}

// recordingState is the receiver's recording state, if it reports one.
func (a *mirrpaneApp) recordingState() *RecordingState {
	if st := a.snap.State; st != nil {
		return st.Recording
	}
	return nil
}

// recordingActive reports whether a recording is in progress.
func (a *mirrpaneApp) recordingActive() bool {
	r := a.recordingState()
	return r != nil && r.Active
}

// recordingConverting reports whether a finished recording is still being
// converted to MP4 in the background.
func (a *mirrpaneApp) recordingConverting() bool {
	r := a.recordingState()
	return r != nil && r.Converting
}

// recordingFormat is the container new recordings are saved in: the user's
// choice from the settings, MP4 by default.
func (a *mirrpaneApp) recordingFormat() string {
	if a.prefs.RecordFormat == "mkv" {
		return "mkv"
	}
	return "mp4"
}

// recordingQuality is the encoder quality target for re-encoded recordings:
// the user's choice from the settings, "high" by default.
func (a *mirrpaneApp) recordingQuality() string {
	switch a.prefs.RecordQuality {
	case "high", "standard", "small":
		return a.prefs.RecordQuality
	default:
		return "high"
	}
}

// recordingNameTemplate is the file name template sent with a new recording:
// the user's template from the settings, or "" for the receiver's default
// MirrPane-{date}-{time}.
func (a *mirrpaneApp) recordingNameTemplate() string {
	return recname.SanitizeTemplate(a.prefs.RecordNameTemplate)
}

// recordingNamePreview renders the template being edited as the next
// recording's file name, with the current source and format.
func (a *mirrpaneApp) recordingNamePreview() string {
	source := "airplay"
	if a.androidLive() {
		source = "android"
	}
	format := a.recordingFormat()
	name := recname.Render(a.recordNameDraft, recname.Values{Time: time.Now(), Source: source, Format: format})
	return name + "." + format
}

// toggleRecording starts a recording, or asks the receiver to finish the one
// in progress. Starting announces the new file here; finishing is announced
// by the snapshot transition that sees the finished record, so a stop caused
// by the stream ending is announced exactly like a manual stop.
func (a *mirrpaneApp) toggleRecording() {
	if a.demo {
		a.pendingToast = "預覽模式無法錄影"
		return
	}
	if a.recordingActive() {
		go func() {
			if err := a.sidecar.StopRecording(); err != nil {
				a.toastAsync("停止錄影失敗：" + err.Error())
			}
		}()
		return
	}
	if a.recordingConverting() {
		a.pendingToast = "正在轉換為 MP4，請稍候"
		return
	}
	dir := a.prefs.RecordDir
	format := a.recordingFormat()
	quality := a.recordingQuality()
	name := a.recordingNameTemplate()
	audioOnly := a.prefs.RecordAudioOnly
	forceEncode := a.prefs.RecordForceEncode
	go func() {
		path, err := a.sidecar.StartRecordingWithOptions(RecordStartOptions{
			Dir:         dir,
			Format:      format,
			Quality:     quality,
			Name:        name,
			AudioOnly:   audioOnly,
			ForceEncode: forceEncode,
		})
		if err != nil {
			a.toastAsync("開始錄影失敗：" + err.Error())
			return
		}
		a.toastAsync("開始錄影：" + filepath.Base(path))
	}()
}

// recordingEndedToast announces a recording that just finished, whether the
// user stopped it, the source ended, or the picture format changed under it.
func (a *mirrpaneApp) recordingEndedToast(r *RecordingState) {
	body, folder := "", ""
	if r.Converting {
		// The receiver was killed before the MP4 conversion finished; the
		// Matroska capture next to the MP4 path is complete and playable.
		name := filepath.Base(mkvPathFor(r.Path))
		if r.Path == "" {
			a.pendingToast = "MP4 轉換尚未完成，已保留 MKV 檔"
			a.notifyDesktop("mirrpane-recording", "錄影已結束", a.pendingToast, nil)
			return
		}
		msg := "MP4 轉換尚未完成，已保留 " + name
		a.pendingToastAction = &toastAction{
			msg:    msg,
			label:  "開啟資料夾",
			folder: filepath.Dir(r.Path),
		}
		body, folder = msg, filepath.Dir(r.Path)
	} else {
		hasFile := r.Path != ""
		name := ""
		if hasFile {
			name = filepath.Base(r.Path)
		}
		switch {
		case r.Note != "" && hasFile:
			msg := "錄影已結束：" + r.Note + "（已儲存 " + name + "）"
			a.pendingToastAction = &toastAction{
				msg:    msg,
				label:  "開啟資料夾",
				folder: filepath.Dir(r.Path),
			}
			body, folder = msg, filepath.Dir(r.Path)
		case r.Note != "":
			a.pendingToast = "錄影已結束：" + r.Note
			body = a.pendingToast
		case hasFile:
			detail := ""
			if r.ElapsedMs > 0 || r.Bytes > 0 {
				detail = fmt.Sprintf("（%s · %s）", formatRecordClock(r.ElapsedMs), formatRecordBytes(r.Bytes))
			}
			msg := "已儲存錄影：" + name + detail
			a.pendingToastAction = &toastAction{
				msg:    msg,
				label:  "開啟資料夾",
				folder: filepath.Dir(r.Path),
			}
			body, folder = msg, filepath.Dir(r.Path)
		default:
			a.pendingToast = "錄影已結束"
			body = a.pendingToast
		}
	}
	var onClick func()
	if folder != "" {
		onClick = func() {
			if err := openFolder(folder); err != nil {
				a.pendingToast = "無法開啟資料夾：" + err.Error()
			}
		}
	}
	a.notifyDesktop("mirrpane-recording", "錄影已結束", body, onClick)
}

// mkvPathFor returns the Matroska work file an MP4 recording was captured to:
// the same stem with the .mkv extension, or empty for an empty path.
func mkvPathFor(mp4Path string) string {
	if mp4Path == "" {
		return ""
	}
	return strings.TrimSuffix(mp4Path, filepath.Ext(mp4Path)) + ".mkv"
}

// formatRecordClock renders a recording length as m:ss (h:mm:ss past an hour).
func formatRecordClock(ms int64) string {
	s := ms / 1000
	if s < 0 {
		s = 0
	}
	h := s / 3600
	m := (s % 3600) / 60
	sec := s % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%d:%02d", m, sec)
}

// formatRecordBytes renders a recording size compactly in binary units,
// carrying a value that would round up to 1024 of its unit into the next one
// (1048575 bytes is 1.0 MiB, not 1024 KiB).
func formatRecordBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		if n+(1<<19) >= 1<<30 {
			return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
		}
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		if n+512 >= 1<<20 {
			return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
		}
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// presentFrame polls the latest decoded frame on the UI thread and updates UI
// presentation FPS. Called from the video surface's Draw callback so frame
// pacing uses Painter.AnimationFrame without rebuilding the view tree.
func (a *mirrpaneApp) presentFrame(now time.Time) bool {
	if a.closed.Load() {
		return false
	}
	if a.fpsStart.IsZero() {
		a.fpsStart = now
	}
	prevW, prevH := a.bitmap.Size()
	adopted := false
	if a.frameSrc != nil && a.adoptFrame() {
		a.fpsFrames++
		a.lastNewFrame = now
		adopted = true
	}
	if elapsed := now.Sub(a.fpsStart); elapsed >= time.Second {
		a.uiFPS = float64(a.fpsFrames) / elapsed.Seconds()
		a.fpsFrames, a.fpsStart = 0, now
	}
	if bw, bh := a.bitmap.Size(); (bw != prevW || bh != prevH) && a.win != nil && !a.win.IsDestroyed() {
		if st := a.snap.State; st == nil || st.Width <= 0 || st.Height <= 0 {
			a.win.Invalidate()
		}
	}
	return adopted
}

// adoptFrame takes the newest picture from the frame source and presents it.
// NV12 pictures are preferred: the sidecar's normal output is NV12 planes,
// which the GPU converts while sampling. RGBA pictures (demo, synthetic and
// test sources, or an older producer) go through presentVideoFrame.
func (a *mirrpaneApp) adoptFrame() bool {
	if nv, ok := a.frameSrc.(NV12FrameSource); ok {
		if f, ok := nv.LatestNV12(); ok && f != nil {
			a.presentVideoNV12(f)
			a.notePictureOrientation(f.Width, f.Height)
			return true
		}
	}
	if img, ok := a.frameSrc.Latest(); ok && img != nil {
		a.presentVideoFrame(img)
		a.notePictureOrientation(img.Rect.Dx(), img.Rect.Dy())
		return true
	}
	return false
}

// Only the UI thread enqueues changes. Coalesce slider events while keeping
// any pending disk write or audio update, so the final settings win.
func (a *mirrpaneApp) queuePrefs(change prefChange) {
	if a.closed.Load() {
		return
	}
	select {
	case pending := <-a.prefChanges:
		change.save = change.save || pending.save
		change.audio = change.audio || pending.audio
	default:
	}
	a.prefChanges <- change
}

// prefsSaveDebounce coalesces a burst of preference changes (a slider drag
// sends one per pointer move) into a single disk write. Audio changes are
// still applied to the receiver at once, so a volume drag is not delayed.
const prefsSaveDebounce = 300 * time.Millisecond

func (a *mirrpaneApp) writePreferences() {
	defer a.workers.Done()
	var (
		pending    UIPrefs
		hasPending bool
		timer      *time.Timer
		timerC     <-chan time.Time
	)
	flushSave := func() {
		if !hasPending {
			return
		}
		prefs := pending
		pending, hasPending = UIPrefs{}, false
		if err := prefs.Save(a.installDir); err != nil {
			a.toastAsync("儲存偏好失敗：" + err.Error())
		}
	}
	for {
		select {
		case change, ok := <-a.prefChanges:
			if !ok {
				flushSave()
				return
			}
			// Audio first: the audible change must not wait for disk I/O.
			if change.audio && !a.demo && !a.closed.Load() {
				if err := a.sidecar.SetAudio(&change.prefs.Muted, &change.prefs.Volume); err != nil && !errors.Is(err, ErrNotRunning) {
					a.toastAsync("套用音量失敗：" + err.Error())
				}
			}
			if change.save {
				pending, hasPending = change.prefs, true
				if timer == nil {
					timer = time.NewTimer(prefsSaveDebounce)
					timerC = timer.C
				}
			}
		case <-timerC:
			timer, timerC = nil, nil
			flushSave()
		}
	}
}

func (a *mirrpaneApp) savePrefs(next UIPrefs) {
	next = next.Sanitize()
	if next == a.prefs {
		return
	}
	prevHud := a.prefs.ShowHud
	audio := next.Muted != a.prefs.Muted || next.Volume != a.prefs.Volume
	a.prefs = next
	a.hudVisible.Store(next.ShowHud)
	a.updateCheckOn.Store(next.CheckUpdates)
	if !prevHud && next.ShowHud && !a.demo {
		a.sidecar.triggerPoll()
	}
	a.queuePrefs(prefChange{prefs: next, save: true, audio: audio})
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

// shortcut reports whether the key was pressed this frame for the first time.
// MyGo sets the auto-repeat flag when Shortcut consumes the key, so asking
// ShortcutRepeated right after the match distinguishes a held key from a
// fresh press.
func shortcut(c *ui.Context, mods ui.Modifiers, key ui.Key) bool {
	return c.Shortcut(mods, key) && !c.ShortcutRepeated()
}

// disconnect asks the receiver to drop the session. Only an acknowledged
// disconnect returns to the waiting screen; a receiver that cannot be reached
// leaves the window as it was and the failure is shown to the user.
func (a *mirrpaneApp) disconnect() {
	if a.demo {
		a.pendingToast = "預覽模式使用模擬訊號"
		return
	}
	go func() { a.applyDisconnect(a.sidecar.Disconnect()) }()
}

// applyDisconnect turns one disconnect attempt into what the user sees. A
// failure is reported and leaves fullscreen alone, so a still-live picture is
// not silently windowed.
func (a *mirrpaneApp) applyDisconnect(err error) bool {
	if err != nil {
		a.toastAsync("中斷連線失敗：" + err.Error())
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
		a.pendingToast = "已中斷連線，等待重新連接"
	})
}

func (a *mirrpaneApp) openLogs() {
	a.logLines = a.sidecar.LogTail(40)
	a.logsScroll = ui.ScrollState{Y: math.MaxFloat32}
	a.showSettings = false
	a.showShortcuts = false
	a.settingsConfirm = ""
	a.settingsDiscardConfirm = false
	a.showLogs = true
}

func (a *mirrpaneApp) openShortcuts() {
	a.showSettings = false
	a.showLogs = false
	a.showAndroid = false
	a.settingsConfirm = ""
	a.settingsDiscardConfirm = false
	a.showShortcuts = true
}

// ---------- Android (scrcpy) session ----------

// androidState is the receiver's Android session state, if it reports one.
func (a *mirrpaneApp) androidState() *AndroidState {
	if st := a.snap.State; st != nil {
		return st.Android
	}
	return nil
}

// androidLive reports a running Android session that owns the display.
func (a *mirrpaneApp) androidLive() bool {
	st := a.snap.State
	s := a.androidState()
	return st != nil && st.Source == "android" && s != nil && s.Phase == "live"
}

// androidActive reports a session that is starting or running.
func (a *mirrpaneApp) androidActive() bool {
	s := a.androidState()
	return s != nil && (s.Phase == "connecting" || s.Phase == "live")
}

// androidDisplayOff reports that the phone panel is blanked while the
// session keeps mirroring and accepting input.
func (a *mirrpaneApp) androidDisplayOff() bool {
	s := a.androidState()
	return s != nil && s.Phase == "live" && s.DisplayOff
}

// androidDisplayOffTarget reports the panel state a toggle acts on: the
// user's last requested target while a request or snapshot poll is in flight,
// otherwise the receiver's polled state.
func (a *mirrpaneApp) androidDisplayOffTarget() bool {
	if a.androidDisplayHaveWant {
		return a.androidDisplayWantOff
	}
	return a.androidDisplayOff()
}

// toggleAndroidDisplay blanks or restores the phone panel. Rapid presses flip
// the requested target and one worker sends the resulting states in order, so
// two quick Ctrl+O presses alternate instead of both targeting the stale
// polled snapshot; the receiver's polled state reconciles the target once it
// arrives.
func (a *mirrpaneApp) toggleAndroidDisplay() {
	if a.demo {
		a.pendingToast = "預覽模式無法使用熄屏操控"
		return
	}
	a.androidDisplayWantOff = !a.androidDisplayOffTarget()
	a.androidDisplayHaveWant = true
	a.androidDisplayPresses++
	if !a.androidDisplayBusy {
		a.androidDisplayBusy = true
		a.sendAndroidDisplay()
	}
}

// sendAndroidDisplay sends the pending panel target through the sidecar. A
// press while the request is in flight updates androidDisplayWantOff; the
// completion then sends the newer target, so requests reach the receiver in
// press order and the last press wins. A failed request still carries the
// chain on when a press landed meanwhile; only a failure with no newer press
// settles the toggle and reports the error.
func (a *mirrpaneApp) sendAndroidDisplay() {
	wantOff := a.androidDisplayWantOff
	epoch := a.androidDisplayEpoch
	presses := a.androidDisplayPresses
	go func() {
		err := a.sidecar.AndroidDisplayPower(!wantOff)
		a.dispatchUI(func() {
			if epoch != a.androidDisplayEpoch {
				// The session ended while the request was in flight; its
				// answer no longer describes the current session.
				a.androidDisplaySettled.Add(1)
				return
			}
			if err != nil {
				if a.androidDisplayHaveWant && a.androidDisplayPresses != presses {
					// A press landed while this request was failing, so the
					// last requested target has not reached the receiver yet:
					// send it rather than dropping it.
					a.sendAndroidDisplay()
					return
				}
				a.androidDisplayBusy = false
				a.androidDisplayHaveWant = false
				// Already on the UI thread (dispatchUI); set the toast directly.
				a.pendingToast = "切換手機螢幕失敗：" + err.Error()
				a.androidDisplaySettled.Add(1)
				return
			}
			if a.androidDisplayHaveWant && a.androidDisplayWantOff != wantOff {
				// A newer press changed the target meanwhile: send it next.
				a.sendAndroidDisplay()
				return
			}
			a.androidDisplayBusy = false
			a.reconcileAndroidDisplay()
			if a.androidLive() {
				if wantOff {
					a.pendingToast = "手機螢幕已熄滅，畫面與操作不中斷"
				} else {
					a.pendingToast = "手機螢幕已點亮"
				}
			}
			a.androidDisplaySettled.Add(1)
		})
	}()
}

// reconcileAndroidDisplay drops the pending target once the polled receiver
// state agrees with it, or when the Android session ends (which also
// invalidates any request still in flight from that session).
func (a *mirrpaneApp) reconcileAndroidDisplay() {
	if !a.androidLive() {
		if a.androidDisplayHaveWant || a.androidDisplayBusy {
			a.androidDisplayHaveWant = false
			a.androidDisplayBusy = false
			a.androidDisplayEpoch++
		}
		return
	}
	if a.androidDisplayBusy || !a.androidDisplayHaveWant {
		return
	}
	if a.androidDisplayOff() == a.androidDisplayWantOff {
		a.androidDisplayHaveWant = false
	}
}

func (a *mirrpaneApp) openAndroid() {
	a.showSettings = false
	a.showLogs = false
	a.showShortcuts = false
	a.showAndroid = true
	a.androidErr = ""
	a.androidPolledAt = time.Time{}
	a.androidPollFastUntil = time.Time{}
	a.refreshAndroidDevices()
}

// refreshAndroidDevices reloads the device list and mDNS discovery on a
// worker and publishes the result to the UI. The prologue runs through
// dispatchUI so worker goroutines may call it too: androidLoading and
// androidErr are UI-thread state.
func (a *mirrpaneApp) refreshAndroidDevices() { a.refreshAndroidDevicesMode(false) }

// refreshAndroidDevicesQuiet polls in the background without toggling the
// visible loading state, so a steady device list does not rebuild the dialog
// every poll interval.
func (a *mirrpaneApp) refreshAndroidDevicesQuiet() { a.refreshAndroidDevicesMode(true) }

func (a *mirrpaneApp) refreshAndroidDevicesMode(quiet bool) {
	a.dispatchUI(func() {
		if a.demo {
			if !quiet {
				a.androidErr = "預覽模式無法使用 ADB；請從正式版連接 Android 裝置"
			}
			return
		}
		if quiet {
			if a.androidBGLoading {
				return
			}
			a.androidBGLoading = true
		} else {
			if a.androidLoading {
				return
			}
			a.androidLoading = true
			a.androidErr = ""
		}
		go func() {
			// Both are separate adb CLI runs (~50 ms each); run them
			// concurrently so the list appears in about one adb spawn.
			var (
				devices  []AndroidDevice
				services []AndroidMdnsService
				err      error
				wg       sync.WaitGroup
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				devices, err = a.sidecar.AndroidDevices()
			}()
			go func() {
				defer wg.Done()
				// mDNS discovery feeds the wireless section; losing it only
				// costs the auto-fill, so its error is not shown as the
				// dialog's error.
				services, _ = a.sidecar.AndroidMdns()
			}()
			wg.Wait()
			msg := ""
			if err != nil {
				log.Printf("mirrpane: android devices: %v", err)
				msg = androidDeviceErrorText(err.Error())
			}
			a.dispatchUI(func() {
				if quiet {
					a.androidBGLoading = false
				} else {
					a.androidLoading = false
				}
				a.androidDevices = devices
				a.androidMdns = services
				// Refresh the address to the current pairing service while it
				// is app-managed and the user is on the pairing tab: the
				// pairing port changes every time its window opens, so a value
				// kept from an earlier pairing would send the next code to a
				// dead port. A connect endpoint that a successful pair+connect
				// filled in (now shown on the connect tab) is not a pairing
				// address and must not be replaced by one.
				if a.androidWirelessTab == 0 && androidAddressManaged(a.androidAddress, a.androidAddressAuto) {
					if addr, ok := pickPairingAddress(services); ok {
						a.androidAddress, a.androidAddressAuto = addr, addr
					}
				}
				a.androidErr = msg
			})
		}()
	})
}

func (a *mirrpaneApp) connectAndroid(serial string) {
	if a.demo {
		a.pendingToast = "預覽模式無法連接 Android 裝置"
		return
	}
	a.androidErr = ""
	a.androidConnectErr = ""
	a.androidConnectSerial = serial
	a.androidConnectWireless = false
	a.androidConnectErr = ""
	a.androidConnectSerial = ""
	a.androidConnectWireless = false
	keepActive := a.prefs.AndroidKeepAwake
	clipboardSync := a.prefs.AndroidClipboardSync
	go func() {
		if err := a.sidecar.AndroidConnect(serial, a.prefs.AndroidMaxSize, a.prefs.AndroidMaxFPS, a.prefs.AndroidBitRate, keepActive, clipboardSync); err != nil {
			a.toastAsync("連接 Android 失敗：" + err.Error())
		}
	}()
}

// handleAndroidDroppedFiles sends files dropped on the live Android window to
// the phone's Download folder through the receiver.
func (a *mirrpaneApp) handleAndroidDroppedFiles(paths []string) {
	if len(paths) == 0 {
		return
	}
	if a.demo {
		a.pendingToast = "預覽模式無法傳送檔案到手機"
		return
	}
	if a.androidPushBusy {
		a.pendingToast = "正在傳送檔案到手機，請稍候"
		return
	}
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		names = append(names, filepath.Base(p))
	}
	a.androidPushBusy = true
	a.androidPushNames = names
	go func() {
		defer a.dispatchUI(func() {
			a.androidPushBusy = false
			a.androidPushNames = nil
		})
		res, err := a.sidecar.AndroidPushFiles(paths)
		if err != nil {
			a.toastAsync("傳送檔案失敗：" + err.Error())
			return
		}
		a.toastAsync(androidPushToast(res))
	}()
}

// buildAndroidPushBadge shows the transfer in progress over the live picture:
// the files being sent and, when the receiver reports it, how many of the
// batch are on the phone already.
func (a *mirrpaneApp) buildAndroidPushBadge(c *ui.Context, st *ReceiverState) {
	var total, done int
	if st != nil && st.Android != nil {
		total, done = st.Android.PushTotal, st.Android.PushDone
	}
	if done > total {
		done = total
	}
	ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().IgnoreInput(true).ZIndex(66).
		Children(func() {
			ui.Column(c).Width(360).Padding(20, 24).Gap(10).Radius(radiusCard).
				Background(colOverlayBg).Border(1, colModalBorder).
				Shadow(0, 18, 44, 0, colShadow).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, "正在傳送到手機…").Font(fontDisplay).FontSize(17).Bold().TextColor(colInk)
				if names := androidFileList(a.androidPushNames); names != "" {
					ui.Text(c, names).FontSize(12.5).TextColor(colMuted).
						TextAlign(ui.Center).SingleLine().TruncateMiddle().MaxWidth(320)
				}
				progress := "檔案會存到手機的 Download 資料夾；.apk 會直接安裝"
				if total > 0 {
					progress = fmt.Sprintf("已傳送 %d／%d 個檔案", done, total)
				}
				ui.Text(c, progress).FontSize(12.5).TextColor(colMuted).FontFeatures("tnum")
			})
		})
}

// androidPushToast summarizes a file drop transfer for the toast.
func androidPushToast(res AndroidPushResult) string {
	installed := map[string]bool{}
	for _, name := range res.Installed {
		installed[name] = true
	}
	var pushed []string
	for _, name := range res.Pushed {
		if !installed[name] {
			pushed = append(pushed, name)
		}
	}
	renamedSuffix := ""
	if len(res.Renamed) > 0 {
		r := res.Renamed[0]
		renamedSuffix = fmt.Sprintf("（同名檔案已改名：%s → %s", r.From, r.To)
		if len(res.Renamed) > 1 {
			renamedSuffix += fmt.Sprintf(" 等 %d 個", len(res.Renamed))
		}
		renamedSuffix += "）"
	}
	successSummary := func() string {
		switch {
		case len(res.Installed) > 0 && len(pushed) > 0:
			return "已安裝 APK：" + androidFileList(res.Installed) + "；已傳送到手機的 Download 資料夾：" + androidFileList(pushed)
		case len(res.Installed) > 0:
			return "已安裝 APK：" + androidFileList(res.Installed)
		default:
			return "已傳送到手機的 Download 資料夾：" + androidFileList(res.Pushed)
		}
	}
	successCount := len(res.Installed) + len(pushed)
	switch {
	case successCount == 0 && len(res.Failed) == 0:
		return "沒有可傳送的檔案" + renamedSuffix
	case len(res.Failed) == 0:
		return successSummary() + renamedSuffix
	case successCount == 0:
		f := res.Failed[0]
		return fmt.Sprintf("傳送檔案失敗：%s（%s）%s", filepath.Base(f.Path), f.Error, renamedSuffix)
	default:
		f := res.Failed[0]
		if len(res.Installed) == 0 && len(res.Renamed) == 0 {
			return fmt.Sprintf("已傳送 %d 個檔案到手機；%d 個失敗（%s：%s）", len(res.Pushed), len(res.Failed), filepath.Base(f.Path), f.Error)
		}
		return fmt.Sprintf("%s；%d 個失敗（%s：%s）%s", successSummary(), len(res.Failed), filepath.Base(f.Path), f.Error, renamedSuffix)
	}
}

// androidFileList names up to three files, then counts the rest.
func androidFileList(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, "、")
	}
	return strings.Join(names[:3], "、") + fmt.Sprintf(" 等 %d 個檔案", len(names))
}

func (a *mirrpaneApp) disconnectAndroid() {
	if a.demo {
		return
	}
	go func() {
		if err := a.sidecar.AndroidDisconnect(); err != nil {
			a.toastAsync("中斷 Android 失敗：" + err.Error())
		}
	}()
}

func (a *mirrpaneApp) pairAndroidWireless() {
	if a.demo || a.androidActionBusy != "" || adbMissingError(a.androidErr) {
		return
	}
	address := strings.TrimSpace(a.androidAddress)
	code := strings.TrimSpace(a.androidPairCode)
	if address == "" || code == "" {
		a.pendingToast = "請輸入配對位址與 6 位數配對碼"
		return
	}
	a.androidActionBusy = "正在配對…"
	known := a.androidMdns
	go func() {
		defer a.dispatchUI(func() { a.androidActionBusy = "" })
		guid, err := a.sidecar.AndroidPair(address, code)
		if err != nil {
			a.toastAsync("配對失敗：" + err.Error() + androidConnHint("pair", err, address, known))
			a.refreshAndroidDevices()
			return
		}
		// Pairing uses its own port. The connect service carries the same
		// guid, so mDNS finds the wireless-debugging endpoint without asking
		// the user to retype the port that changes on every toggle. Another
		// phone's record may already be listed, so poll until this device's
		// endpoint appears; never fall back to an unrelated host.
		services, ep, ok := a.waitConnectEndpoint(guid, address)
		if len(services) > 0 {
			a.dispatchUI(func() { a.androidMdns = services })
		}
		if !ok {
			a.toastAsync("配對成功，但沒有找到可自動連線的無線偵錯服務；請填入手機無線偵錯主頁顯示的 IP:連接埠，按「無線連線」")
			a.refreshAndroidDevices()
			return
		}
		if err := a.sidecar.AndroidWireless(ep); err != nil {
			a.toastAsync("配對成功，但自動無線連線失敗：" + err.Error() +
				androidConnHint("wireless", err, ep, services))
			a.refreshAndroidDevices()
			return
		}
		a.dispatchUI(func() {
			// Show the endpoint that just connected on the 已配對連線 tab; it
			// is not a pairing address, so later device refreshes leave it
			// alone.
			a.androidAddress, a.androidAddressAuto, a.androidWirelessTab = ep, ep, 1
			a.androidConnectSerial = ep
			a.androidConnectWireless = true
			next := a.prefs
			next.AndroidLastAddress = ep
			a.savePrefs(next)
		})
		a.toastAsync("配對成功，已無線連線 " + ep)
		a.refreshAndroidDevices()
	}()
}

// waitConnectEndpoint polls adb's mDNS view after a successful pair until it
// yields the endpoint of the device just paired: the connect record can
// trail the pairing dialog by a moment, and another phone's record may
// already be listed, so a non-empty answer alone is not enough.
func (a *mirrpaneApp) waitConnectEndpoint(guid, pairedAddr string) ([]AndroidMdnsService, string, bool) {
	var services []AndroidMdnsService
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(600 * time.Millisecond)
		}
		if latest, err := a.sidecar.AndroidMdns(); err == nil {
			services = latest
		}
		if ep, ok := pickConnectEndpoint(services, guid, pairedAddr); ok {
			return services, ep, true
		}
	}
	return services, "", false
}

func (a *mirrpaneApp) connectAndroidWireless() {
	if a.demo || a.androidActionBusy != "" || adbMissingError(a.androidErr) {
		return
	}
	address := strings.TrimSpace(a.androidAddress)
	if address == "" {
		a.pendingToast = "請輸入「IP:連接埠」"
		return
	}
	a.androidActionBusy = "正在連線…"
	a.androidConnectErr = ""
	a.androidConnectSerial = address
	a.androidConnectWireless = true
	known := a.androidMdns
	go func() {
		defer a.dispatchUI(func() { a.androidActionBusy = "" })
		if err := a.sidecar.AndroidWireless(address); err != nil {
			a.toastAsync("無線連線失敗：" + err.Error() + androidConnHint("wireless", err, address, known))
			return
		}
		a.toastAsync("已無線連線 " + address)
		a.dispatchUI(func() {
			next := a.prefs
			next.AndroidLastAddress = address
			a.savePrefs(next)
		})
		a.refreshAndroidDevices()
	}()
}

// androidDeviceLabel maps adb's state words onto the chips the dialog shows.
func androidDeviceLabel(state string) (string, ui.Color) {
	switch state {
	case "device":
		return "已授權", colOK
	case "unauthorized":
		return "待授權", colWarn
	case "offline":
		return "離線", colDanger
	default:
		return state, colMuted
	}
}

// mDNS service types a phone advertises for wireless debugging: the pairing
// dialog listens on its own port, and adb connect needs the connect port.
const (
	mdnsPairingType = "_adb-tls-pairing._tcp"
	mdnsConnectType = "_adb-tls-connect._tcp"
)

// pickPairingAddress returns the advertised pairing endpoint when exactly one
// is on the network, so the dialog can pre-fill the address whose port
// changes every time the pairing window opens.
func pickPairingAddress(services []AndroidMdnsService) (string, bool) {
	var found []string
	for _, svc := range services {
		if svc.Type == mdnsPairingType {
			found = append(found, svc.Address)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

// androidAddressManaged reports whether the current address may be replaced
// by a freshly discovered pairing service: the field is empty, or still holds
// the value the app itself wrote and the user has not edited it.
func androidAddressManaged(addr, auto string) bool {
	return addr == "" || (auto != "" && addr == auto)
}

// pickConnectEndpoint chooses the _adb-tls-connect service belonging to the
// device that was just paired: the pairing guid names the service exactly,
// and without a guid match only an unambiguous same-host endpoint counts.
// Endpoints on other hosts never qualify — they belong to other phones — so
// the caller reports "no connect service" instead of connecting to the wrong
// device.
func pickConnectEndpoint(services []AndroidMdnsService, guid, pairedAddr string) (string, bool) {
	var onHost []string
	for _, svc := range services {
		if svc.Type != mdnsConnectType {
			continue
		}
		if guid != "" && svc.Name == guid {
			return svc.Address, true
		}
		if pairedAddr != "" && adb.SameEndpointHost(pairedAddr, svc.Address) {
			onHost = append(onHost, svc.Address)
		}
	}
	if len(onHost) == 1 {
		return onHost[0], true
	}
	return "", false
}

// androidConnHint explains the address mistakes behind the two frequent
// wireless-debugging failures: the pairing and connect ports are different,
// the pairing port dies with its window, and every toggle of wireless
// debugging changes the connect port.
func androidConnHint(action string, err error, addr string, services []AndroidMdnsService) string {
	msg := err.Error()
	refused := strings.Contains(msg, "cannot connect") ||
		strings.Contains(msg, "failed to connect") ||
		strings.Contains(msg, "refused") ||
		strings.Contains(msg, "拒絕連線") ||
		strings.Contains(msg, "10061")
	var svcType string
	for _, svc := range services {
		if svc.Address == addr {
			svcType = svc.Type
			break
		}
	}
	switch action {
	case "pair":
		if svcType == mdnsConnectType {
			return "；這是「連線」用的位址。配對請用「使用配對碼配對裝置」視窗顯示的 IP:連接埠"
		}
		if refused || strings.Contains(msg, "protocol fault") {
			return "；無法連上配對埠。請確認「使用配對碼配對裝置」視窗仍開著（關閉即失效），並使用該視窗顯示的 IP:連接埠"
		}
	case "wireless":
		if svcType == mdnsPairingType {
			return "；這是「配對」視窗的位址。請先按「配對」；連線請用無線偵錯主頁（或下方已發現服務）的 IP:連接埠"
		}
		if refused {
			return "；連線遭拒代表該埠沒有服務在監聽。請確認無線偵錯仍開啟，並以手機目前顯示的 IP:連接埠為準（重新開啟無線偵錯後埠號會改變）"
		}
	}
	return ""
}

func (a *mirrpaneApp) streaming() bool {
	return a.snap.Phase == PhaseLive || a.snap.Phase == PhaseInterrupted
}

func (a *mirrpaneApp) rotateRight() {
	a.quarterTurns = (a.quarterTurns + 1) % 4
	a.pendingToast = fmt.Sprintf("畫面旋轉 %d°", a.quarterTurns*90)
	// A resting picture (a static Android screen or a paused sender) sends no
	// new frame, so adapt the window's proportions here instead of waiting
	// for the next adopted frame.
	if (a.videoPicture != nil || a.videoYUV != nil) && a.bitmap != nil {
		if w, h := a.bitmap.Size(); w > 0 && h > 0 {
			a.notePictureOrientation(w, h)
		}
	}
}

func (a *mirrpaneApp) toggleFlip() {
	next := a.prefs
	next.FlipHorizontal = !next.FlipHorizontal
	a.savePrefs(next)
	if next.FlipHorizontal {
		a.pendingToast = "已開啟水平鏡像翻轉"
	} else {
		a.pendingToast = "已關閉水平鏡像翻轉"
	}
}

func (a *mirrpaneApp) toggleFill() {
	next := a.prefs
	next.FillViewport = !next.FillViewport
	a.savePrefs(next)
	if next.FillViewport {
		a.pendingToast = "縮放模式：填滿視窗"
	} else {
		a.pendingToast = "縮放模式：完整比例"
	}
}

func (a *mirrpaneApp) toggleHud() {
	next := a.prefs
	next.ShowHud = !next.ShowHud
	a.savePrefs(next)
}

func (a *mirrpaneApp) toggleMute() {
	next := a.prefs
	next.Muted = !next.Muted
	a.savePrefs(next)
	if next.Muted {
		a.pendingToast = "已靜音"
	} else {
		a.pendingToast = "已恢復聲音"
	}
}

func (a *mirrpaneApp) screenshotsDir() string {
	return filepath.Join(a.installDir, "screenshots")
}

// ensureScreenshotsDir creates the screenshots folder. A fresh portable
// install ships without it, and Explorer cannot open a path that does not
// exist.
func (a *mirrpaneApp) ensureScreenshotsDir() error {
	return os.MkdirAll(a.screenshotsDir(), 0o755)
}

// openScreenshots creates the screenshots folder first and reports a failure
// to create or open it instead of doing nothing.
func (a *mirrpaneApp) openScreenshots() {
	if err := a.ensureScreenshotsDir(); err != nil {
		a.pendingToast = "無法建立截圖資料夾：" + err.Error()
		return
	}
	if err := openFolder(a.screenshotsDir()); err != nil {
		a.pendingToast = "無法開啟截圖資料夾：" + err.Error()
	}
}

// openInstallDir opens the program folder and reports a failure.
func (a *mirrpaneApp) openInstallDir() {
	if err := openFolder(a.installDir); err != nil {
		a.pendingToast = "無法開啟程式資料夾：" + err.Error()
	}
}

// recordingsDir is where the receiver saves recordings: the folder chosen in
// the settings, or the default recordings folder beside the program.
func (a *mirrpaneApp) recordingsDir() string {
	if dir := sanitizeRecordDir(a.prefs.RecordDir); dir != "" {
		return dir
	}
	return filepath.Join(a.installDir, "recordings")
}

// recordingsDirLabel describes the recordings folder in the settings row.
func (a *mirrpaneApp) recordingsDirLabel() string {
	if dir := sanitizeRecordDir(a.prefs.RecordDir); dir != "" {
		return dir
	}
	return filepath.Join(a.installDir, "recordings") + "（預設）"
}

// openRecordings creates the recordings folder first and reports a failure
// to create or open it instead of doing nothing.
func (a *mirrpaneApp) openRecordings() {
	dir := a.recordingsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		a.pendingToast = "無法建立錄影資料夾：" + err.Error()
		return
	}
	if err := openFolder(dir); err != nil {
		a.pendingToast = "無法開啟錄影資料夾：" + err.Error()
	}
}

// pickFolder shows the system folder picker starting in start and returns the
// chosen folder, or "" when the user cancels. Tests replace it so they never
// open a native dialog.
var pickFolder = func(parent *mygo.Window, title, start string) (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:      parent,
		Title:       title,
		DefaultPath: start,
		Directory:   true,
	})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// chooseRecordingsDir lets the user pick the recordings folder in the native
// folder picker and stores the choice. Cancelling leaves the setting alone.
func (a *mirrpaneApp) chooseRecordingsDir() {
	start := a.recordingsDir()
	// Open the picker inside the current folder. A folder that cannot be
	// created (a disconnected drive, say) is left to the picker, which falls
	// back to its parent.
	_ = os.MkdirAll(start, 0o755)
	dir, err := pickFolder(a.uiWindow(), "選擇錄影儲存位置", start)
	if err != nil {
		a.pendingToast = "無法開啟資料夾選擇器：" + err.Error()
		return
	}
	if dir == "" {
		return
	}
	next := a.prefs
	next.RecordDir = sanitizeRecordDir(dir)
	// Picking the default folder stores the empty value, so the default keeps
	// following the program folder.
	if next.RecordDir == filepath.Join(a.installDir, "recordings") {
		next.RecordDir = ""
	}
	if next.RecordDir == a.prefs.RecordDir {
		return
	}
	a.savePrefs(next)
	a.pendingToast = "錄影將儲存到：" + a.recordingsDir()
}

// barShown reports whether the live top bar is on screen. It is shared by the
// bar and the HUD so the HUD's top offset cannot disagree with the bar.
func (a *mirrpaneApp) barShown(interrupted bool) bool {
	if interrupted {
		// The interrupted card carries every action the bar would offer, and
		// its full-window backdrop would dim the bar into unclickable ghosts.
		return false
	}
	return a.barVisible || a.displayMenuOpen || a.moreMenuOpen
}

// liveBarPeekZone is how far from the top of the window the pointer reveals a
// manually hidden toolbar, in DIPs. It covers the toolbar's own resting place
// (Top(14) plus its height), so arriving at the top edge lands on the bar.
const liveBarPeekZone = 40

// hideLiveBar hides the toolbar at the user's request. Unlike an auto-hidden
// bar it stays hidden while the pointer moves over the picture; it returns on
// the B shortcut, on F10, at the top edge of the window, on a click of an
// AirPlay picture, or when the next session starts.
func (a *mirrpaneApp) hideLiveBar() {
	a.barVisible = false
	a.barLocked = true
	a.displayMenuOpen, a.moreMenuOpen = false, false
}

// showLiveBar reveals the toolbar, cancelling a manual hide, and restarts the
// auto-hide clock. It is called from snapshot delivery and key handlers, not
// from a build, so the clock restarts at zero and the next frame that draws
// the bar starts it on the frame clock (Context.Now).
func (a *mirrpaneApp) showLiveBar() {
	a.barVisible = true
	a.barLocked = false
	a.barLastMove = time.Time{}
}

// toggleLiveBar hides the live toolbar when it is on screen and reveals it
// when it is not (the B shortcut).
func (a *mirrpaneApp) toggleLiveBar() {
	if a.barVisible {
		a.hideLiveBar()
		return
	}
	a.showLiveBar()
}

// audioOnly reports a live session that carries sound but no picture, which
// the receiver marks with the "audio" reason.
func audioOnly(st *ReceiverState) bool {
	return st != nil && st.Reason == "audio"
}

// audioArtworkTile draws the cover the sender announced, or a quiet music tile
// when it sent none.
func (a *mirrpaneApp) audioArtworkTile(c *ui.Context, size float32) {
	ui.Box(c).Width(size).Height(size).Radius(radiusMenu).
		Background(colWell).Border(1, colHairline).Clip().Shrink(0).Children(func() {
		if a.nowArtwork != nil {
			ui.Image(c, a.nowArtwork).FillWidth().FillHeight()
			return
		}
		ui.Box(c).Fill().Center().Children(func() {
			ui.Icon(c, icons.music).Width(30).Height(30).TextColor(colAccentText)
		})
	})
}

// maxArtworkPixels bounds the cover a sender may announce. The bytes are
// untrusted and only the RTSP body size is capped, so a short file can still
// declare a huge picture and make the decoder allocate gigabytes.
const maxArtworkPixels = 16 << 20

// artworkRetryPause is how long a failed cover waits before it is fetched
// again while its id stays current.
const artworkRetryPause = 10 * time.Second

// artworkMaxAttempts bounds how many times one cover id is fetched before it
// is given up on; a new id starts fresh.
const artworkMaxAttempts = 3

// decodeArtwork decodes a sender-supplied cover defensively: the declared
// size is checked from the header before any pixel buffer exists, and a
// decoder panic is treated as a failed cover rather than crashing the app.
func decodeArtwork(data []byte) (src ui.ImageSource) {
	defer func() {
		if recover() != nil {
			src = nil
		}
	}()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > 1<<16 || cfg.Height > 1<<16 ||
		int64(cfg.Width)*int64(cfg.Height) > maxArtworkPixels {
		return nil
	}
	b, err := ui.DecodeBitmapScaled(data, 512)
	if err != nil {
		return nil
	}
	return b
}

// syncNowArtwork follows the announced ArtworkID: a new id downloads the
// picture on a worker and installs it on the UI thread; a session without a
// track releases the picture. A failed id is remembered while it stays
// current — so a receiver that answers 404 does not turn every poll into
// another download attempt — but it is retried after a pause and again
// whenever the id changes, so a transient error never blacklists the cover
// for good.
func (a *mirrpaneApp) syncNowArtwork(snap Snapshot) {
	id := ""
	if snap.State != nil && snap.State.NowPlaying != nil {
		id = snap.State.NowPlaying.ArtworkID
	}
	if id != a.nowArtworkLast {
		a.nowArtworkLast = id
		a.nowArtworkAttempts = 0
		a.nowArtworkRetry = time.Time{}
	}
	if id == "" {
		a.nowArtwork, a.nowArtworkID, a.nowArtworkLoad = nil, "", ""
		return
	}
	if a.demo || a.closed.Load() || id == a.nowArtworkID || id == a.nowArtworkLoad {
		return
	}
	if a.nowArtworkAttempts >= artworkMaxAttempts || time.Now().Before(a.nowArtworkRetry) {
		return
	}
	delay := a.artworkRetryDelay
	if delay <= 0 {
		delay = artworkRetryPause
	}
	// A cover still on screen belongs to a different track: drop it rather
	// than showing it beside the new title while this one loads.
	a.nowArtwork, a.nowArtworkID = nil, ""
	a.nowArtworkLoad = id
	a.nowArtworkSeq++
	seq := a.nowArtworkSeq
	go func() {
		data, err := a.sidecar.FetchArtwork()
		if a.closed.Load() {
			return
		}
		var src ui.ImageSource
		if err == nil && len(data) > 0 {
			src = decodeArtwork(data)
		}
		a.dispatchUI(func() {
			if a.closed.Load() || a.nowArtworkLoad != id || a.nowArtworkSeq != seq || a.nowArtworkLast != id {
				return // a newer load already superseded this one
			}
			a.nowArtworkLoad = ""
			if src == nil {
				a.nowArtworkAttempts++
				a.nowArtworkRetry = time.Now().Add(delay)
				if a.nowArtworkAttempts < artworkMaxAttempts {
					// No snapshot diff re-runs syncNowArtwork while the id stays
					// current, so the retry schedules itself. The timer fires on
					// its own goroutine and hops to the UI thread.
					time.AfterFunc(delay, func() {
						if a.closed.Load() {
							return
						}
						a.dispatchUI(func() {
							if !a.closed.Load() && a.nowArtworkLast == id && a.nowArtworkLoad == "" &&
								a.nowArtworkID != id && a.nowArtworkSeq == seq {
								a.syncNowArtwork(a.snap)
							}
						})
					})
				}
				if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
					win.Invalidate() // show the placeholder beside the new title
				}
				return
			}
			a.nowArtwork, a.nowArtworkID = src, id
			if win := a.uiWindow(); win != nil && !win.IsDestroyed() {
				win.Invalidate()
			}
		})
	}()
}

// androidStillFPS is the frame rate below which the live bar calls an Android
// picture still: scrcpy sends frames only when the phone's screen changes, so
// a resting screen reports one or two frames a second where AirPlay would
// report its stream rate. Above it the number is real motion on the phone.
const androidStillFPS = 5

// Fixed chrome widths of the Android live capsule, used to choose its layout
// from the real content (buildLiveTopBar) and checked by
// TestAndroidBarFoldsNavFromContent.
const (
	// barRestWideAndroid is everything in the wide capsule besides the sender,
	// the "·" separator and the meta line: row padding 25, status lamp 14,
	// five rules 35, fourteen 30-DIP icon buttons 420 (five navigation
	// controls, recording, mute, snapshot, pin, full screen, logs, settings,
	// hide and disconnect), volume slider 70, display caret 46, twenty-four
	// 1-DIP gaps 24, border 2.
	barRestWideAndroid = float32(636)
	// barRestNarrowAndroid is the same with the five navigation buttons and
	// their rule folded into More, the wider 7-DIP icon padding and the
	// 72-DIP slider: padding 25, lamp 14, four rules 28, nine 32-DIP buttons
	// 288, slider 76, display caret 48, eighteen gaps 18, border 2.
	barRestNarrowAndroid = float32(499)
)

func (a *mirrpaneApp) takeSnapshot() {
	go func() {
		path, err := a.sidecar.TakeSnapshot()
		if err != nil {
			a.toastAsync("截圖失敗：" + err.Error())
			return
		}
		msg := "已儲存截圖：" + filepath.Base(path)
		if copyPNGToClipboard(path) {
			msg = "已儲存截圖並複製到剪貼簿：" + filepath.Base(path)
		}
		a.toastActionAsync(msg, "開啟資料夾", filepath.Dir(path))
	}()
}

// copyPNGToClipboard puts the PNG file at path on the system clipboard as an
// image. It reports whether the clipboard accepted it; the saved file stays
// the primary result either way.
func copyPNGToClipboard(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return false
	}
	return mygo.Clipboard.Write(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, data)))) == nil
}

func (a *mirrpaneApp) toastActionAsync(msg, label, folder string) {
	win := a.uiWindow()
	if win == nil || win.IsDestroyed() {
		return
	}
	win.Update(func() {
		a.pendingToastAction = &toastAction{msg: msg, label: label, folder: folder}
	})
}

// defaultConfigDraft is the receiver configuration a fresh install runs with.
func defaultConfigDraft() configDraft {
	return configDraft{
		name:        "鏡屏",
		resKey:      "1920x1080",
		maxFps:      60,
		decoderMode: "auto",
		colorRange:  "auto",
		scaleFilter: "fast",
		audioBuffer: "balanced",
	}
}

// configDraftFromState seeds the settings draft from the receiver's live state.
func configDraftFromState(st *ReceiverState) configDraft {
	draft := defaultConfigDraft()
	if st == nil {
		return draft
	}
	if st.TargetWidth > 0 && st.TargetHeight > 0 {
		draft.resKey = fmt.Sprintf("%dx%d", st.TargetWidth, st.TargetHeight)
	}
	if st.MaxFPS == 30 {
		draft.maxFps = 30
	}
	if st.DecoderMode != "" {
		draft.decoderMode = st.DecoderMode
	}
	if st.ColorRange != "" {
		draft.colorRange = st.ColorRange
	}
	if st.ScaleFilter != "" {
		draft.scaleFilter = st.ScaleFilter
	}
	if st.AudioBuffer != "" {
		draft.audioBuffer = st.AudioBuffer
	}
	draft.requireApproval = st.RequireApproval
	draft.broadcastInterface = st.BroadcastInterface
	draft.name = st.Name
	return draft
}

// openSettings seeds the config.json drafts from the latest receiver state,
// or from config.json itself while the receiver is booting or failed and has
// no state to report, so the dialog never shows built-in defaults in place of
// the user's saved settings.
func (a *mirrpaneApp) openSettings() {
	if a.showSettings {
		return
	}
	a.showLogs = false
	a.showShortcuts = false
	a.settingsConfirm = ""
	a.settingsDiscardConfirm = false
	a.settingsScroll = ui.ScrollState{}
	var draft configDraft
	if st := a.snap.State; st != nil {
		draft = configDraftFromState(st)
	} else {
		draft = LoadConfigDraft(a.installDir)
	}
	a.configDraft = draft
	a.initialConfig = draft
	a.recordNameDraft = a.prefs.RecordNameTemplate
	if a.recordNameDraft == "" {
		a.recordNameDraft = recname.Default
	}
	// The playback device list is fetched fresh from the receiver.
	a.audioDevicesLoaded = false
	a.audioDevicesErr = ""
	a.showSettings = true
}

// saveConfigAndRestart writes the graphics/audio drafts into config.json and
// restarts the sidecar so they take effect, mirroring the old UI's
// "儲存並重啟" button.
//
// The settings dialog is closed only once the restart is accepted; while a
// previous restart is still running the draft stays open so an edit cannot be
// dropped without the user seeing it.
func (a *mirrpaneApp) saveConfigAndRestart() {
	if a.demo {
		a.pendingToast = "預覽模式使用模擬訊號"
		return
	}
	if a.restarting || a.closed.Load() {
		a.pendingToast = "接收器正在重新啟動，請稍候再儲存"
		return
	}
	patch := a.configDraft.changes(a.initialConfig)
	a.showSettings = false
	if len(patch) == 0 {
		a.restartReceiver(nil, "")
		return
	}
	a.restartReceiver(func() error { return SaveConfigPatch(a.installDir, patch) }, "接收設定已儲存")
}

// An offline or starting receiver may not have supplied its real settings.
// Only fields the user edited should be merged into its existing config file.
func (draft configDraft) changes(original configDraft) map[string]any {
	patch := map[string]any{}
	// Compare trimmed names on both sides: a saved name with stray whitespace
	// must not open settings already dirty.
	if name := strings.TrimSpace(draft.name); name != "" && name != strings.TrimSpace(original.name) {
		patch["name"] = name
	}
	if res, ok := resolutionPresets[draft.resKey]; ok && draft.resKey != original.resKey {
		patch["width"], patch["height"] = res[0], res[1]
	}
	if draft.maxFps != original.maxFps {
		patch["maxFps"] = draft.maxFps
	}
	if draft.decoderMode != original.decoderMode {
		patch["decoderMode"] = draft.decoderMode
	}
	if draft.colorRange != original.colorRange {
		patch["colorRange"] = draft.colorRange
	}
	if draft.scaleFilter != original.scaleFilter {
		patch["scaleFilter"] = draft.scaleFilter
	}
	if draft.audioBuffer != original.audioBuffer {
		patch["audioBuffer"] = draft.audioBuffer
	}
	if draft.requireApproval != original.requireApproval {
		patch["requireApproval"] = draft.requireApproval
	}
	if iface := strings.TrimSpace(draft.broadcastInterface); iface != strings.TrimSpace(original.broadcastInterface) {
		patch["broadcastInterface"] = iface
	}
	return patch
}

func (draft configDraft) tabDirty(original configDraft, tab int) bool {
	switch tab {
	case 0:
		name := strings.TrimSpace(draft.name)
		return (name != "" && name != strings.TrimSpace(original.name)) || draft.requireApproval != original.requireApproval
	case 1:
		return draft.resKey != original.resKey ||
			draft.maxFps != original.maxFps ||
			draft.decoderMode != original.decoderMode ||
			draft.colorRange != original.colorRange ||
			draft.scaleFilter != original.scaleFilter ||
			strings.TrimSpace(draft.broadcastInterface) != strings.TrimSpace(original.broadcastInterface)
	case 3:
		return draft.audioBuffer != original.audioBuffer
	default:
		return false
	}
}

// restartConvertWait and shutdownConvertWait bound how long a receiver restart
// or window close waits for a finished MP4 recording to finish converting
// before the receiver is killed. Variables so tests can shorten them.
var (
	restartConvertWait  = 10 * time.Second
	shutdownConvertWait = 3 * time.Second
)

// settleRecording asks the receiver to finish any active recording and waits
// (bounded by wait) for an MP4 conversion already under way, returning the
// receiver's last recording state. A nil result means nothing was recording
// and nothing was converting. A conversion still running when wait expires is
// returned with Converting set; the caller kills the receiver and removes the
// partial file. stop, when not nil, ends the conversion wait early (the app
// is closing).
func (a *mirrpaneApp) settleRecording(wait time.Duration, stop func() bool) *RecordingState {
	var ended *RecordingState
	if a.sidecar.StopRecording() == nil {
		rec, err := a.sidecar.RecordingResult()
		if err != nil || rec == nil {
			return &RecordingState{Note: "接收器已重新啟動"}
		}
		ended = rec
	} else {
		// Nothing was recording, but a previous MP4 conversion may still be
		// running and must not be cut off either.
		rec, err := a.sidecar.RecordingResult()
		if err != nil || rec == nil || !rec.Converting {
			return nil
		}
		ended = rec
	}
	if ended.Converting {
		if settled := a.sidecar.waitRecordingSettled(wait, stop); settled != nil {
			ended = settled
		}
	}
	return ended
}

// Only one restart can own the settings and sidecar at a time. A failed edit
// still brings the receiver back with the original configuration. It reports
// whether this call took ownership, so a caller can keep its draft open when a
// previous restart is still running.
func (a *mirrpaneApp) restartReceiver(edit func() error, message string) bool {
	if a.demo {
		a.pendingToast = "預覽模式使用模擬訊號"
		return false
	}
	if a.restarting || a.closed.Load() {
		return false
	}
	a.restarting = true
	a.workers.Add(1)
	go func() {
		defer a.workers.Done()
		// The receiver process is killed, not asked to quit: an open recording
		// would lose its pending blocks and final index, so finish it first.
		// StopRecording fails with 409 when nothing records; on success the
		// state still names the saved file. A finished MP4 recording may still
		// be converting: give the conversion time to finish before the kill,
		// and when it does not, keep the complete Matroska capture and drop
		// only the partial MP4. The new receiver starts with Seq 0 and never
		// reports the old recording, so its ending is announced here.
		ended := a.settleRecording(restartConvertWait, a.closed.Load)
		a.sidecar.Stop()
		if ended != nil && ended.Converting {
			_ = os.Remove(ended.Path + ".partial")
		}
		if edit != nil {
			if err := edit(); err != nil {
				message = "更新設定失敗：" + err.Error()
			}
		}
		if !a.closed.Load() {
			a.sidecar.Start()
			a.dispatchUI(func() {
				a.restarting = false
				if ended != nil {
					a.recordingEndedToast(ended)
					return
				}
				a.pendingToast = message
			})
		}
	}()
	return true
}

func (a *mirrpaneApp) view(c *ui.Context) {
	if a.closed.Load() {
		return
	}
	c.SetTheme(a.theme)

	if a.pendingToast != "" {
		c.Toast(a.pendingToast)
		a.pendingToast = ""
	}
	if a.pendingAnnounce != "" {
		c.Announce(a.pendingAnnounce)
		a.pendingAnnounce = ""
	}
	if ta := a.pendingToastAction; ta != nil {
		a.pendingToastAction = nil
		folder := ta.folder
		c.ToastAction(ta.msg, ta.label, func() {
			if err := openFolder(folder); err != nil {
				a.pendingToast = "無法開啟資料夾：" + err.Error()
			}
		})
	}

	// Global keyboard shortcuts. Modifier shortcuts are checked first; the
	// single-letter ones are skipped while a text field has focus.
	//
	// MyGo only sets ShortcutRepeated when Shortcut consumes the key, so the
	// repeat check has to follow each match. Checking it once before the
	// matches let every auto-repeat frame run the action again.
	if shortcut(c, 0, ui.KeyF11) {
		a.toggleFullScreen()
	}
	modalOpen := a.showSettings || a.showLogs || a.showAndroid || a.showShortcuts
	if !modalOpen {
		if shortcut(c, 0, ui.KeyF1) || (!c.FocusTakesText() && shortcut(c, ui.Shift, ui.KeySlash)) {
			a.openShortcuts()
		}
		if shortcut(c, 0, ui.KeyEscape) {
			a.handleEscapeShortcut(c)
		}
		// F10 only acts where the live toolbar can actually be built; the
		// interrupted screen hides the bar and carries its own actions, so a
		// press there must not queue a focus that lands on a later frame.
		if shortcut(c, 0, ui.KeyF10) && a.snap.Phase == PhaseLive {
			a.showLiveBar()
			a.focusLiveBar = true
		}
		if shortcut(c, 0, ui.KeyF2) && a.androidLive() {
			a.showAndroidText = true
			a.androidTextDraft = ""
		}
		if shortcut(c, ui.Ctrl, ui.KeyD) && a.streaming() {
			a.disconnect()
		}
		if shortcut(c, ui.Ctrl, ui.KeyO) && a.androidLive() {
			a.toggleAndroidDisplay()
		}
	}
	if shortcut(c, ui.Ctrl, ui.KeyT) {
		a.toggleAlwaysOnTop()
		if a.alwaysOnTop {
			a.pendingToast = "視窗已置頂"
		} else {
			a.pendingToast = "已取消視窗置頂"
		}
	}
	if shortcut(c, ui.Ctrl, ui.KeyL) {
		a.openLogs()
	}
	if shortcut(c, ui.Ctrl, ui.KeyComma) {
		a.openSettings()
	}
	if shortcut(c, ui.Ctrl, ui.KeyK) {
		// Alias for Ctrl+, because an active IME can swallow punctuation
		// chords before the app sees them.
		a.openSettings()
	}
	if shortcut(c, ui.Ctrl, ui.KeyS) && a.streaming() && !audioOnly(a.snap.State) {
		a.takeSnapshot()
	}
	if shortcut(c, ui.Ctrl, ui.KeyR) && a.snap.Phase == PhaseLive {
		a.toggleRecording()
	}
	if !modalOpen && !c.FocusTakesText() && a.streaming() {
		// Picture-only shortcuts stay off for an audio-only session: there is
		// no picture to rotate or fill, and persisting the change would
		// silently transform the next video session.
		if !audioOnly(a.snap.State) {
			if shortcut(c, 0, ui.KeyR) {
				a.rotateRight()
			}
			if shortcut(c, 0, ui.KeyH) {
				a.toggleFlip()
			}
			if shortcut(c, 0, ui.KeyZ) {
				a.toggleFill()
			}
		}
		if shortcut(c, 0, ui.KeyM) {
			a.toggleMute()
		}
		if shortcut(c, 0, ui.KeyI) {
			a.toggleHud()
		}
		if shortcut(c, 0, ui.KeyB) && a.snap.Phase == PhaseLive {
			a.toggleLiveBar()
		}
	}
	if a.androidLive() && !modalOpen && !a.barFocused && !a.barKeyboardHold && !a.displayMenuOpen && !a.moreMenuOpen && !c.FocusTakesText() {
		if shortcut(c, ui.Ctrl|ui.Shift, ui.KeyV) {
			if text := c.ReadClipboard(); text != "" {
				a.sendAndroidText(text)
			} else {
				a.pendingToast = "剪貼簿沒有可貼上的文字"
			}
		} else {
			a.forwardAndroidKeys(c)
		}
	} else {
		a.releaseAndroidKeys()
	}

	root := ui.Box(c).Fill().Background(colGround)
	// mygo reports punctuation keys as KeyUnknown while Ctrl is held, so the
	// settings shortcut is also matched by the physical key code.
	root.ObserveInput(func(ev ui.InputEvent) {
		switch ev.Kind {
		case ui.InputKeyDown, ui.InputKeyUp:
			a.lastInputWasKey = true
		case ui.InputPointerDown, ui.InputPointerMove, ui.InputPointerUp:
			a.lastInputWasKey = false
		}
		if ev.Kind == ui.InputKeyDown && !ev.Repeat && ev.Mods&ui.Ctrl != 0 &&
			(ev.Key == ui.KeyComma || ev.Code == ui.CodeComma) && !a.showSettings {
			a.openSettings()
			if a.win != nil && !a.win.IsDestroyed() {
				a.win.Invalidate()
			}
		}
	})
	root.Children(func() {
		switch a.snap.Phase {
		case PhaseBooting:
			a.buildBootingScreen(c)
		case PhaseWaiting:
			a.buildWaitingScreen(c)
		case PhaseConnecting:
			if a.snap.State != nil && a.snap.State.PendingSender != nil {
				a.buildWaitingScreen(c)
			} else {
				a.buildConnectingScreen(c)
			}
		case PhaseLive:
			a.buildLiveScreen(c, false)
		case PhaseInterrupted:
			a.buildLiveScreen(c, true)
		case PhaseFailed:
			a.buildFailedScreen(c)
		}
	})

	a.buildLogsModal(c)
	a.buildSettingsModal(c)
	a.buildAndroidModal(c)
	a.buildAndroidTextModal(c)
	a.buildShortcutsModal(c)
	mirrpaneToastViewport(c)
}

// idleShell lays out every non-streaming screen: at >= 920 DIPs wide the 248px
// Console Rail anchors the left edge beside the main stage; narrower windows
// collapse the rail into the top masthead row.
func (a *mirrpaneApp) idleShell(c *ui.Context, statusColor ui.Color, endpoint *ReceiverState, buildStage func(availW, innerW float32)) {
	availW, availH := c.Size()
	if availW >= 920 {
		ui.Row(c).Fill().Children(func() {
			a.consoleRail(c, statusColor, endpoint, availH)
			stage := stageSurface(c)
			stage.Children(func() {
				a.idleChrome(c)
				stageW := availW - 248
				pad := float32(48)
				if stageW < 920 {
					pad = 32
				}
				// The rail anchors the left edge; the stage's column centers in
				// what is left so a wide window does not read as left-heavy.
				ui.Scroll(c).Fill().Children(func() {
					ui.Column(c).FillWidth().MinHeight(availH).Padding(24, pad, 40, pad).
						Justify(ui.Center).AlignItems(ui.Center).Children(func() {
						buildStage(availW, stageW-pad*2)
					})
				})
			})
		})
		return
	}

	root := heroRoot(c)
	root.Children(func() {
		a.idleChrome(c)
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().MinHeight(availH).Padding(20, 24).Children(func() {
				masthead(c, "AirPlay 接收器")
				ui.Column(c).Grow(1).Justify(ui.Center).FillWidth().Padding(16, 0).Children(func() {
					buildStage(availW, availW-48)
				})
			})
		})
	})
}

// consoleRail is the 248px full-height left navigation and status rail. It owns
// the endpoint summary — address, canvas size and the copy button — so the
// stage never repeats them.
func (a *mirrpaneApp) consoleRail(c *ui.Context, statusColor ui.Color, st *ReceiverState, availH float32) {
	ui.Scroll(c).Width(248).FillHeight().Shrink(0).Background(colGround).
		BorderWidth(0, 1, 0, 0).BorderColor(colHairline).Children(func() {
		ui.Column(c).FillWidth().MinHeight(availH).Padding(22, 16, 26, 16).Gap(20).Children(func() {
			masthead(c, "AirPlay 接收器")

			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Box(c).Padding(0, 8, 4, 8).Children(func() { sectionLabel(c, "端點摘要") })
				well(c).FillWidth().Padding(13, 14).Gap(6).Children(func() {
					airplayStatus := "待機監聽"
					switch a.snap.Phase {
					case PhaseBooting:
						airplayStatus = "啟動中"
					case PhaseConnecting:
						airplayStatus = "配對中"
					case PhaseFailed:
						airplayStatus = a.failedTitle()
						if a.snap.Runtime {
							airplayStatus = "已中斷"
						}
					}
					if a.androidActive() {
						airplayStatus = "Android"
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(7).Children(func() {
						statusDot(c, statusColor, 7)
						ui.Text(c, "AirPlay 無線鏡像").FontSize(12.5).FontWeight(600).
							TextColor(colInk).Grow(1).SingleLine()
						pill(c, airplayStatus, statusColor)
					})
					ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(2)
					if st != nil && (a.snap.Phase == PhaseWaiting || a.snap.Phase == PhaseConnecting) {
						addr := fmt.Sprintf("%s:%d", nonEmpty(st.IP, "127.0.0.1"), st.Port)
						ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
							ui.Column(c).Grow(1).Gap(2).Children(func() {
								ui.Text(c, "區域網路位址").FontSize(12.5).TextColor(colFaint)
								ui.Text(c, addr).Font(fontMono).FontSize(13.5).FontWeight(600).
									TextColor(colInk).FontFeatures("tnum").SingleLine()
							})
							if iconButtonSized(c, "rail-copy-addr", icons.copy, "複製位址", false, false, 6).Clicked() {
								c.WriteClipboard(addr)
								c.Toast("已複製 " + addr)
							}
						})
						ui.Textf(c, "%d × %d · %d fps", st.TargetWidth, st.TargetHeight, st.MaxFPS).
							Font(fontMono).FontSize(12.5).TextColor(colMuted).FontFeatures("tnum").SingleLine()
						if st.MDNSRetrying || st.MDNSLastError != "" {
							msg := "mDNS 廣播重試中…"
							if st.MDNSLastError != "" {
								msg = "mDNS 廣播失敗，重試中：" + st.MDNSLastError
							}
							ui.Text(c, msg).FontSize(12).TextColor(colWarn).SingleLine().TruncateMiddle().Tooltip(msg)
						} else if st.MDNSInterface != "" {
							ui.Text(c, "mDNS 廣播介面："+st.MDNSInterface).FontSize(12).TextColor(colFaint).SingleLine()
						}
					} else {
						// Before the receiver reports the port it bound, name the
						// AirPlay convention port it prefers.
						port := 7000
						if st != nil && st.Port != 0 {
							port = st.Port
						}
						hint := "等待接收器啟動並開始 mDNS 廣播"
						if a.snap.Phase == PhaseFailed {
							hint = "可重試啟動或檢視記錄"
							if a.snap.Runtime {
								hint = "可重新啟動或檢視記錄"
							}
						}
						ui.Textf(c, "連接埠 %d", port).Font(fontMono).FontSize(12.5).FontWeight(600).
							TextColor(colInk).FontFeatures("tnum").SingleLine()
						ui.Text(c, hint).FontSize(12.5).TextColor(colMuted).SingleLine()
					}
				})
			})

			ui.Column(c).FillWidth().Gap(6).Children(func() {
				ui.Box(c).Padding(0, 8, 4, 8).Children(func() { sectionLabel(c, "連接與工具") })
				railItem(c, "rail-android", icons.phone, "Android 裝置", a.androidActive(), true, func() {
					ui.Text(c, "ADB").Font(fontMono).FontSize(12.5).TextColor(colFaint)
				}, a.openAndroid).AccessSelected(a.androidActive())
				railItem(c, "rail-rebroadcast", icons.refresh, "重新廣播", false, false, nil, func() {
					a.restartReceiver(nil, "接收器已重新啟動")
				})
				railItem(c, "rail-screenshots", icons.folder, "開啟截圖資料夾", false, false, nil, a.openScreenshots)
			})

			ui.Spacer(c)

			ui.Row(c).FillWidth().Padding(6, 10, 0, 10).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "MirrPane").Font(fontMono).FontSize(12.5).TextColor(colFaint)
				ui.Spacer(c)
				ui.Text(c, "v"+appVersion).Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
			})
		})
	})
}

func (a *mirrpaneApp) buildBootingScreen(c *ui.Context) {
	a.idleShell(c, colWarn, nil, func(availW, innerW float32) {
		cardW := min(float32(480), innerW)
		card(c, cardW).AlignItems(ui.Center).Gap(14).Children(func() {
			brandTile(c, 48)
			statusPill(c, "正在啟動接收器", colWarn)
			msg := a.snap.Message
			if msg == "" {
				msg = "正在初始化接收環境…"
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, msg).FontSize(13.5).TextColor(colSecondary)
			})
			ui.Row(c).Gap(10).Children(func() {
				softButton(c, "boot-logs", icons.logs, "查看日誌", false, a.openLogs)
				softButton(c, "boot-restart", icons.refresh, "重新啟動", false, func() {
					a.restartReceiver(nil, "")
				})
			})
		})
	})
}

func (a *mirrpaneApp) buildWaitingScreen(c *ui.Context) {
	st := a.snap.State
	if st == nil {
		s := defaultReceiverState()
		st = &s
	}
	statusCol := colOK
	if st.PendingSender != nil {
		statusCol = colWarn
	}

	a.idleShell(c, statusCol, st, func(availW, innerW float32) {
		stackW := min(float32(780), innerW)
		ui.Column(c).Width(stackW).Gap(18).AlignItems(ui.Start).Children(func() {
			// A device waiting for manual approval is the one action that
			// matters: it replaces the connect card until it is answered.
			if p := st.PendingSender; p != nil {
				statusPill(c, "等待核准連線", colWarn)
				a.buildApprovalCard(c, p, min(float32(500), stackW))
				if len(st.PendingSenders) > 1 {
					others := st.PendingSenders[1:]
					ui.Column(c).Width(min(float32(500), stackW)).Gap(4).Children(func() {
						ui.Textf(c, "另有 %d 個待核准裝置（較新的請求優先）", len(others)).
							FontSize(12.5).TextColor(colMuted)
						for _, o := range others {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								ui.Text(c, nonEmpty(o.Label, nonEmpty(o.Remote, "未知裝置"))).
									FontSize(12.5).TextColor(colInk).SingleLine().Grow(1)
								ui.Text(c, shortFingerprint(o.Fingerprint)).Font(fontMono).FontSize(12).
									TextColor(colFaint).FontFeatures("tnum")
								ui.Textf(c, "%d 秒前", o.AgeSeconds).FontSize(12).TextColor(colFaint)
							})
						}
					})
				}
				return
			}
			a.buildConnectCard(c, st, availW, stackW)
			// Wide windows keep these actions in the rail; the compact layout
			// has no rail, so the row appears under the card instead. The
			// endpoint likewise lives in the rail when there is one.
			if availW < 920 {
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
					softButton(c, "wait-android", icons.phone, "Android 裝置", false, a.openAndroid)
					softButton(c, "wait-rescan", icons.refresh, "重新廣播", false, func() {
						a.restartReceiver(nil, "接收器已重新啟動")
					})
					softButton(c, "wait-shots", icons.folder, "截圖資料夾", false, a.openScreenshots)
				})
			}
		})
	})
}

// buildConnectCard is the waiting screen's single focal card: the state, the
// broadcast name to look for on the sender, and one line saying how to pick
// it. The endpoint (address, canvas, copy) lives once, in the rail summary;
// the compact layout has no rail and keeps it here.
func (a *mirrpaneApp) buildConnectCard(c *ui.Context, st *ReceiverState, availW, cardW float32) {
	name := nonEmpty(st.Name, "鏡屏")
	compact := availW < 920
	titleSize, barH, addrSize := float32(40), float32(48), float32(16.5)
	if compact {
		titleSize, barH, addrSize = 28, 36, 15
	}
	el := card(c, cardW)
	if compact {
		el.Padding(18, 20).Gap(14)
	}
	el.Children(func() {
		statusLine(c, "等待手機或平板連線", colOK)
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(14).Children(func() {
			ui.Box(c).Width(3).Height(barH).Radius(2).Background(colAccent).Shrink(0)
			ui.Column(c).Grow(1).Gap(3).Children(func() {
				ui.Text(c, "接收名稱").FontSize(12.5).FontWeight(600).
					TextColor(colFaint).LetterSpacing(0.4)
				ui.Text(c, name).Font(fontDisplay).FontSize(titleSize).Bold().
					TextColor(colInk).SingleLine()
			})
		})

		if compact {
			addr := fmt.Sprintf("%s:%d", nonEmpty(st.IP, "127.0.0.1"), st.Port)
			well(c).Row().FillWidth().Padding(12, 16).AlignItems(ui.Center).Gap(16).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, "區域網路位址").FontSize(12.5).TextColor(colFaint)
					ui.Text(c, addr).Font(fontMono).FontSize(addrSize).FontWeight(600).
						TextColor(colInk).FontFeatures("tnum").SingleLine()
				})
				softButton(c, "copy-addr", icons.copy, "複製位址", false, func() {
					c.WriteClipboard(addr)
					c.Toast("已複製 " + addr)
				})
			})
			ui.Text(c, "在 iPhone 控制中心 → 螢幕鏡像輸出 → 選擇「"+name+"」").
				FontSize(12.5).TextColor(colMuted)
			ui.Text(c, "裝置與此電腦需在同一個 Wi-Fi 網路。").
				FontSize(12.5).TextColor(colFaint)
			return
		}

		ui.Box(c).FillWidth().Height(1).Background(colHairline)
		ui.Text(c, "在 iPhone 或 iPad 的控制中心點「螢幕鏡像輸出」，選擇「"+name+"」。").
			FontSize(13).TextColor(colSecondary)
		ui.Text(c, "裝置與此電腦需在同一個 Wi-Fi 網路。").
			FontSize(12.5).TextColor(colFaint)
	})
}

// buildApprovalCard answers a sender that waits for manual approval.
func (a *mirrpaneApp) buildApprovalCard(c *ui.Context, p *PendingSender, cardW float32) {
	card(c, cardW).Border(1, colAccent.Alpha(0.45)).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, "新裝置配對請求").FontSize(12.5).Bold().TextColor(colAccentText).LetterSpacing(0.6)
			ui.Spacer(c)
			ui.Textf(c, "%d 秒前", p.AgeSeconds).Font(fontMono).FontSize(12.5).
				TextColor(colFaint).FontFeatures("tnum")
		})
		ui.Column(c).Gap(3).Children(func() {
			ui.Text(c, nonEmpty(p.Label, nonEmpty(p.Remote, "未知裝置"))).
				Font(fontDisplay).FontSize(24).Bold().TextColor(colInk)
			ui.Textf(c, "來源 %s", nonEmpty(p.Remote, "-")).FontSize(12.5).TextColor(colMuted)
		})
		well(c).Row().FillWidth().Padding(10, 12).Radius(radiusControl).
			AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "指紋").FontSize(12.5).TextColor(colFaint)
			ui.Text(c, shortFingerprint(p.Fingerprint)).Font(fontMono).FontSize(12.5).
				TextColor(colMuted).FontFeatures("tnum").Grow(1).SingleLine()
		})
		fp := p.Fingerprint
		ui.Row(c).FillWidth().Justify(ui.End).Gap(10).Children(func() {
			softButton(c, "reject-sender", icons.close, "拒絕", true, func() {
				go func() {
					if err := a.sidecar.RejectSender(fp); err != nil {
						a.toastAsync("拒絕失敗：" + err.Error())
					} else {
						a.toastAsync("已拒絕連線請求")
					}
				}()
			})
			primaryButton(c, "approve-sender", icons.check, "允許連線", func() {
				go func() {
					if err := a.sidecar.ApproveSender(fp); err != nil {
						a.toastAsync("核准失敗：" + err.Error())
					} else {
						a.toastAsync("已核准，請在裝置上再次選取接收器")
					}
				}()
			})
		})
	})
}

func (a *mirrpaneApp) buildConnectingScreen(c *ui.Context) {
	st := a.snap.State
	a.idleShell(c, colAccentText, st, func(availW, innerW float32) {
		cardW := min(float32(480), innerW)
		card(c, cardW).AlignItems(ui.Center).Gap(14).Children(func() {
			brandTile(c, 48)
			statusPill(c, "正在建立鏡像串流", colAccentText)
			device := "AirPlay 裝置"
			if st != nil && st.Sender != "" {
				device = st.Sender
			}
			ui.Text(c, device).Font(fontDisplay).FontSize(26).Bold().TextColor(colInk).TextAlign(ui.Center).
				MaxWidth(cardW - 56)
			reason := "正在配對與協商串流…"
			if st != nil {
				reason = reasonText(st.Reason, reason)
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, reason).FontSize(13).TextColor(colMuted).Grow(1)
			})
			softButton(c, "cancel-connect", icons.power, "中斷連線", true, a.disconnect)
		})
	})
}

// liveStatusSummary is the accessible live-region text: it stays in the
// accessibility tree after the toolbar auto-hides.
func liveStatusSummary(st *ReceiverState, interrupted bool) string {
	if interrupted {
		return "畫面暫時中斷"
	}
	if st == nil {
		return "正在鏡像畫面"
	}
	label := "正在鏡像"
	if st.Sender != "" {
		label += "：" + st.Sender
	}
	if st.Width > 0 && st.Height > 0 {
		label += fmt.Sprintf("，%d×%d", st.Width, st.Height)
	}
	if st.FPS > 0 {
		label += fmt.Sprintf("，%.0f fps", st.FPS)
	}
	return label
}

// handleEscapeShortcut runs the window-level Escape action. The live toolbar
// and idle chrome register it on their own rows so a keyboard-focused control
// there handles Escape before a focus tooltip's overlay shortcut can swallow it.
func (a *mirrpaneApp) handleEscapeShortcut(c *ui.Context) {
	if a.showSettings || a.showLogs || a.showAndroid || a.showShortcuts {
		return
	}
	switch {
	case a.displayMenuOpen || a.moreMenuOpen:
		// Close the menu before exiting fullscreen or sending Back to
		// the Android device behind it.
		a.displayMenuOpen, a.moreMenuOpen = false, false
	case a.fullscreen:
		a.setFullScreen(false)
	case a.androidLive() && !c.FocusTakesText():
		// Escape is Android's Back while a device owns the picture.
		a.forwardInput(AndroidInput{Kind: "back"})
	}
}

func (a *mirrpaneApp) buildLiveScreen(c *ui.Context, interrupted bool) {
	st := a.snap.State
	if st == nil {
		s := defaultReceiverState()
		st = &s
	}
	media := audioOnly(st)
	if interrupted {
		// The interrupted card carries its own actions and no toolbar; drop a
		// focus request that a live frame queued but never consumed.
		a.focusLiveBar = false
	}
	canvasBg := ui.RGB(0, 0, 0)
	if media && !interrupted {
		canvasBg = colGround
	}
	box := ui.Box(c).Fill().Background(canvasBg)
	// The content size as this frame built it: event handlers run after the
	// frame, when the build context reports 0×0, and the window's page area
	// includes the inspector pane development builds show beside the app.
	a.viewW, a.viewH = c.Size()
	// Pointer activity reveals the toolbar, and a double click toggles fullscreen.
	// The handler sits on the video surface, not this box: mygo offers a press
	// to the innermost handler before any child control, so a handler here
	// would take the presses meant for the toolbar drawn over the picture.
	android := a.androidLive()
	// Files dropped on the live Android picture go to the phone's Download
	// folder. Only the unobstructed Android screen takes drops; AirPlay
	// screens and open panels leave them alone.
	dropReady := android && !interrupted && !a.showSettings && !a.showLogs && !a.showAndroid && !a.displayMenuOpen && !a.moreMenuOpen
	dropOver := false
	if dropReady {
		if paths := box.DroppedFiles(); len(paths) > 0 {
			a.handleAndroidDroppedFiles(paths)
		}
		dropOver = box.FileDragOver()
	}
	handleInput := func(ev ui.InputEvent) bool {
		switch ev.Kind {
		case ui.InputPointerMove, ui.InputPointerDown:
			a.barLastMove = c.Now()
			if !a.barVisible {
				reveal := !a.barLocked
				if a.barLocked {
					// A manually hidden bar ignores ordinary pointer movement:
					// it returns at the top edge (hovering there, not mid-drag
					// on Android) or on a click of an AirPlay picture.
					if ev.Kind == ui.InputPointerMove && ev.Y <= liveBarPeekZone && !(android && a.androidPointer) {
						reveal = true
					}
					if ev.Kind == ui.InputPointerDown && !android {
						reveal = true
					}
				}
				if reveal {
					a.barVisible = true
					a.barLocked = false
					a.barHovered = false
					if a.win != nil && !a.win.IsDestroyed() {
						a.win.Invalidate()
					}
				}
			}
			// A double click on an Android picture would send two taps to the
			// phone, so fullscreen keeps to F11 there.
			if !android && ev.Kind == ui.InputPointerDown && ev.Clicks >= 2 && !a.barHovered {
				a.toggleFullScreen()
			}
		}
		// Lift the phone's finger with the mouse's button even when this frame
		// went to a panel opened mid-press, or the Android session gave way to
		// AirPlay: mygo delivers the release only to the handler that took the
		// down, so the up must not be dropped by the guard below. Releases of
		// other buttons leave the press, and the phone's finger, held.
		if ev.Kind == ui.InputPointerUp && a.androidPointer && (ev.Button == 0 || ev.Canceled) {
			a.androidPointerEvent(ev, c)
			return true
		}
		if !android || a.showSettings || a.showLogs || a.showAndroid || a.displayMenuOpen || a.moreMenuOpen {
			return false
		}
		switch ev.Kind {
		case ui.InputPointerDown:
			if ev.Button == 0 {
				a.androidPointerEvent(ev, c)
				// Take the press: mygo delivers the release only to the
				// handler that took the down, and the phone's finger must
				// lift when the mouse does.
				return true
			}
		case ui.InputPointerMove:
			if a.androidPointer {
				a.androidPointerEvent(ev, c)
				// mygo delivers moves to the press taker regardless of the
				// return value; returning true would rebuild the whole view
				// for every move during an Android drag.
				return false
			}
		case ui.InputScroll:
			a.androidScrollEvent(ev, c)
			// Like a drag move, a scroll is forwarded without asking mygo
			// to rebuild the whole view: the live picture paints itself and
			// no ancestor here is a scroll container, so nothing else needs
			// the event.
			return false
		}
		return false
	}
	box.Children(func() {
		// A persistent status region keeps the session accessible when the
		// toolbar auto-hides; the visible overlay disappears, but the screen
		// reader still hears sender, resolution and frame rate changes.
		ui.Box(c.Key("live-status")).Role(ui.RoleStatus).Label(liveStatusSummary(st, interrupted)).
			Absolute().Top(0).Left(0).Width(1).Height(1).Opacity(0).IgnoreInput(true)
		if media && !interrupted {
			ui.Box(c).Fill().HandleInput(handleInput)
		} else {
			a.buildVideoSurface(c, !interrupted).HandleInput(handleInput)
		}

		// Overlay top bar. ZIndex keeps the bar above the GPU-composited video
		// picture, which this mygo version paints over later siblings otherwise.
		showBar := a.barShown(interrupted)
		if !showBar {
			a.barHovered, a.barFocused = false, false
			a.barKeyboardHold = false
		}
		if showBar {
			ui.Column(c).Absolute().Top(14).Left(14).Right(14).AlignItems(ui.Center).
				ZIndex(60).PassThrough().Children(func() {
				a.buildLiveTopBar(c, st, interrupted)
			})
		}

		// Hide the toolbar once the pointer has rested outside it for
		// BarHideSeconds. The decision follows the bar's build, so the hover
		// and focus it reports this frame — not last frame's — keep the bar up
		// when the pointer arrives at the deadline. The bar leaves on the next
		// frame, requested with After so no frame loop runs while it rests.
		if !interrupted && showBar && a.barVisible && a.prefs.BarHideSeconds > 0 &&
			!a.barHovered && !a.barFocused && !a.displayMenuOpen && !a.moreMenuOpen {
			hideDur := time.Duration(a.prefs.BarHideSeconds) * time.Second
			last := a.barLastMove
			if last.IsZero() {
				last = c.Now()
				a.barLastMove = last
			}
			if rem := hideDur - c.Now().Sub(last); rem > 0 {
				c.After(rem + time.Millisecond)
			} else {
				a.barVisible = false
				c.After(time.Millisecond)
			}
		}

		// Audio-only sessions have no picture. When the sender announced the
		// playing track, show it like a record sleeve; otherwise say plainly
		// that only sound is arriving.
		if !interrupted && media {
			var np *NowPlayingState
			if st != nil {
				np = st.NowPlaying
			}
			ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().PassThrough().
				Children(func() {
					// IgnoreInput, not PassThrough: the card is a read-out, so the
					// pointer goes through it to the video surface's double-click
					// and Android touch handling. Children inherit it; the text
					// stays in the accessibility tree.
					ui.Column(c).Width(430).Padding(24).Gap(14).Radius(radiusCard).
						IgnoreInput(true).
						Background(colOverlayBg).Border(1, colModalBorder).
						Shadow(0, 18, 44, 0, colShadow).
						Children(func() {
							ui.Row(c).FillWidth().Gap(18).AlignItems(ui.Center).Children(func() {
								a.audioArtworkTile(c, 118)
								ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
									ui.Row(c).Children(func() { pill(c, "僅音訊", colAccentText) })
									title := "AirPlay 音訊串流"
									if np != nil && np.Title != "" {
										title = np.Title
									}
									ui.Text(c, title).Font(fontDisplay).FontSize(19).Bold().
										TextColor(colInk).MaxLines(2)
									if np != nil && np.Artist != "" {
										ui.Text(c, np.Artist).FontSize(14).TextColor(colSecondary).SingleLine()
									}
									if np != nil && np.Album != "" {
										ui.Text(c, np.Album).FontSize(12.5).TextColor(colMuted).SingleLine()
									}
									ui.Textf(c, "來源裝置：%s", nonEmpty(st.Sender, "AirPlay")).
										FontSize(12.5).TextColor(colFaint).SingleLine()
								})
							})
							if np == nil || np.Title == "" {
								ui.Text(c, "發送端正在播放音訊，沒有視訊畫面。").
									FontSize(12.5).TextColor(colMuted)
							}
						})
				})
		}

		// Drop hint: while files dragged from Explorer hover over the Android
		// picture, say where they will go.
		if dropOver {
			ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().IgnoreInput(true).ZIndex(65).
				Children(func() {
					ui.Column(c).Width(360).Padding(22, 24).Gap(10).Radius(radiusCard).
						Background(colOverlayBg).Border(1, colModalBorder).
						Shadow(0, 18, 44, 0, colShadow).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, icons.folder).Width(26).Height(26).TextColor(colAccentText)
						ui.Text(c, "放開即可傳送到手機").Font(fontDisplay).FontSize(17).Bold().TextColor(colInk)
						ui.Text(c, "檔案會存到手機的 Download 資料夾；.apk 會直接安裝").FontSize(12.5).TextColor(colMuted)
					})
				})
		}

		// Transfer badge: a drop on the Android picture copies the files to
		// the phone over adb, which can take a while for large files; show
		// progress until the receiver answers.
		if !interrupted && a.androidPushBusy {
			a.buildAndroidPushBadge(c, st)
		}

		// Telemetry HUD overlay.
		if a.prefs.ShowHud {
			a.buildHudOverlay(c, st, showBar)
		}
		if !interrupted && !media && (a.prefs.ShowHud || (showBar && st.FPS <= 0)) {
			c.After(time.Second)
		}

		// Recording badge: stays visible after the toolbar hides, so a running
		// recording is never silent on screen, and lingers while the finished
		// capture is converted to MP4.
		if !interrupted {
			if rec := a.recordingState(); rec != nil && (rec.Active || rec.Converting) {
				a.buildRecordBadge(c, rec)
			}
		}

		// Interrupted overlay card over the frozen last frame.
		if interrupted {
			ui.Column(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Center().
				Background(colScrim).ZIndex(70).Children(func() {
				ui.Column(c).Width(430).Padding(26).Gap(14).Radius(radiusCard).
					Background(colOverlayBg).Border(1, colWarn.Alpha(0.45)).
					Shadow(0, 18, 48, 0, colShadow).
					AlignItems(ui.Center).Children(func() {
					statusPill(c, "串流中斷", colWarn)
					ui.Text(c, "畫面暫時中斷").Font(fontDisplay).FontSize(20).Bold().TextColor(colInk)
					ui.Text(c, reasonText(st.Reason, "等待傳送端恢復串流或重新連線…")).
						FontSize(12.5).TextColor(colMuted).TextAlign(ui.Center).MaxWidth(430 - 52)
					ui.Row(c).Gap(10).Children(func() {
						if a.fullscreen {
							softButton(c, "int-fs-exit", icons.fullscreen, "離開全螢幕", false, func() {
								a.setFullScreen(false)
							})
						}
						softButton(c, "int-restart", icons.refresh, "重啟接收器", false, func() {
							a.restartReceiver(nil, "")
						})
						primaryButton(c, "int-disconnect", icons.power, "返回等待畫面", a.disconnect)
					})
				})
			})
		}
	})
}

func (a *mirrpaneApp) buildLiveTopBar(c *ui.Context, st *ReceiverState, interrupted bool) {
	displayFPS := st.FPS
	if displayFPS <= 0 {
		displayFPS = a.uiFPS
	}
	resText := fmt.Sprintf("%dx%d", st.Width, st.Height)
	if st.Width <= 0 || st.Height <= 0 {
		bw, bh := a.bitmap.Size()
		resText = fmt.Sprintf("%dx%d", bw, bh)
	}
	viewW, _ := c.Size()
	media := audioOnly(st)
	android := a.androidLive()

	// The meta line: resolution and rate, plus the Android tags.
	rate := fmt.Sprintf("%.0f fps", displayFPS)
	if android && displayFPS < androidStillFPS {
		// scrcpy sends frames only when the screen changes, so a resting phone
		// would report one or two fps where AirPlay reports its stream rate;
		// name the stillness instead.
		rate = "靜止"
	}
	meta := fmt.Sprintf("%s · %s", resText, rate)
	textColor := colMuted
	if media {
		meta = "僅音訊 · AAC-ELD"
		textColor = colAccentText
	}
	if android {
		meta += " · Android"
		textColor = colAccentText
		if st.Android != nil && !st.Android.Audio {
			meta += " · 無音訊"
		}
		if a.androidDisplayOffTarget() {
			meta += " · 熄屏"
		}
	}
	metaMax := float32(250)
	if android {
		metaMax = 340
	}

	compact := viewW < 720
	rec := a.recordingState()
	recActive := rec != nil && rec.Active
	recConverting := rec != nil && !recActive && rec.Converting
	recIcon := icons.record
	recLabel := "開始錄影 (Ctrl+R)"
	recTip := recLabel
	recMenuLabel := "開始錄影"
	recClock := ""
	recExtra := float32(0)
	if recActive {
		recIcon = icons.recordStop
		recLabel = "停止錄影 (Ctrl+R)"
		recTip = recLabel
		if rec.Bytes > 0 {
			recTip += " · " + formatRecordBytes(rec.Bytes)
		}
		if rec.Path != "" {
			recTip += " · " + filepath.Base(rec.Path)
		}
		recMenuLabel = "停止錄影"
		recClock = formatRecordClock(rec.ElapsedMs)
	} else if recConverting {
		// The previous recording is still being converted to MP4; the button
		// stays visible and a press explains why it cannot start yet.
		recLabel = "正在轉換為 MP4…"
		recTip = recLabel
		recMenuLabel = recLabel
	}
	// When recording or converting, the toolbar button expands from a bare
	// icon into a compact pill showing the elapsed clock or "轉換中". Measure
	// its extra width so Android layout folding and the capsule cap account
	// for it without altering the idle barRestWideAndroid constant.
	if !compact && (recActive || recConverting) {
		pillText := recClock
		pillFont := fontMono
		borderExtra := float32(0)
		if recConverting {
			pillText = "轉換中"
			pillFont = fontText
			borderExtra = 2
		}
		textW, _ := c.MeasureText(0, ui.Span{Text: pillText, Font: pillFont, Size: 12.5, Weight: 600})
		pad := float32(7)
		if android {
			pad = 6
		}
		pillW := (pad+2)*2 + 16 + 5 + textW + borderExtra
		baseW := 18 + pad*2
		if pillW > baseW {
			recExtra = pillW - baseW + 2
		}
	}

	// The capsule is capped at viewW-28 (14 DIP margins each side). Below 720
	// DIP the compact layout drops the meta line and the window controls. On
	// Android the wide and narrow capsules are sized from their real content:
	// the wide layout takes the five navigation buttons, and the narrow one
	// folds them into More. Wide is used only when the device name (capped)
	// and the full meta line fit; otherwise narrow; otherwise compact. That
	// keeps "· 熄屏" and "· 無音訊" from ever being squeezed out and never
	// truncates the device name.
	avail := max(float32(280), viewW-28)
	// Six navigation controls (Back, Home, Recents, Rotate, screen-off and
	// recording) plus the meta text need more than the capsule's cap at small
	// widths, so the layout is chosen from the measured content: wide only
	// while the capped device name and the full meta line fit beside every
	// control, otherwise narrow (navigation and recording fold into More),
	// otherwise compact. That also keeps "· 熄屏" (and "· 無音訊" on Android 10
	// and older) from being the ellipsized tail of the meta line.
	narrowAndroid := false
	if android && !compact {
		senderNat, _ := c.MeasureText(0, ui.Span{Text: nonEmpty(st.Sender, "AirPlay"), Font: fontText, Size: 13.5, Weight: 600})
		metaNat, _ := c.MeasureText(0, ui.Span{Text: meta, Font: fontMono, Size: 12.5})
		sepNat, _ := c.MeasureText(0, ui.Span{Text: "·", Font: fontText, Size: 12.5})
		sepW := sepNat + 6 // the separator's MarginStart
		needs := func(rest, senderCap, metaCap float32) float32 {
			// +6 is the meta line's MarginStart.
			return rest + min(senderNat, senderCap) + sepW + 6 + min(metaNat, metaCap)
		}
		switch {
		case needs(barRestWideAndroid+recExtra, 160, metaMax) <= avail:
			// Wide: every control has its own button.
		case needs(barRestNarrowAndroid, 120, metaMax) <= avail:
			narrowAndroid = true
		default:
			compact = true
		}
	}
	showMore := compact || narrowAndroid
	if !showMore {
		// The More button is not built in wide layouts; an open popover whose
		// anchor is gone would panic on the next frame. Crossing the width
		// threshold closes it.
		a.moreMenuOpen = false
	}

	// A paper strip resting on the video: an opaque face with a warm shadow,
	// small corners, no blur. The Android capsule may take the whole cap: its
	// layout was chosen to fit inside it.
	maxBarW := min(float32(840)+recExtra, avail)
	if android {
		maxBarW = avail
	}
	shell := ui.Box(c).MaxWidth(maxBarW).Radius(radiusCard).
		Shadow(0, 10, 30, 0, colShadow)

	iconPad := float32(7)
	sliderW := float32(72)
	if android && !showMore {
		iconPad = 6
		sliderW = 66
	}
	var barHasKeyboardFocus bool
	noteBarFocus := func(el ui.Element) ui.Element {
		if el.FocusVisible() {
			barHasKeyboardFocus = true
		}
		return el
	}
	barBtn := func(key any, ic *ui.SVG, tip string, active, danger bool) ui.Element {
		return noteBarFocus(iconButtonSized(c, key, ic, tip, active, danger, iconPad))
	}

	var dispBtn, moreBtn ui.Element
	shell.Children(func() {
		bar := ui.Row(c).Padding(6, 10, 6, 15).Gap(1).AlignItems(ui.Center).Radius(radiusCard).
			Background(colGlass).Border(1, colModalBorder)
		// Hovered and FocusWithin are read as the bar builds: mygo rebuilds when
		// the pointer comes over it, leaves, or the keyboard focus changes, and
		// while a control holds either the hide timer stays paused. FocusWithin
		// is also true after a pointer click focuses a button, so only a
		// keyboard-visible focus (or F10's explicit hold) counts as barFocused.
		focused := bar.FocusWithin()
		if a.displayMenuOpen || a.moreMenuOpen {
			// A menu takes focus out of the bar; remember it as keyboard
			// context so returning focus to its trigger keeps the bar up.
			a.barKeyboardHold = true
		}
		if !focused && !a.displayMenuOpen && !a.moreMenuOpen {
			a.barKeyboardHold = false
		}
		if bar.Shortcut(0, ui.KeyEscape) {
			a.handleEscapeShortcut(c)
		}
		bar.Children(func() {
			// Sender and stream quality.
			lamp := colOK
			if interrupted {
				lamp = colWarn
			}
			ui.Box(c).MarginEnd(7).Children(func() { statusDot(c, lamp, 7) })
			senderMax := float32(180)
			if android && !showMore {
				senderMax = 160
			} else if android || compact {
				senderMax = 120
			}
			ui.Text(c, nonEmpty(st.Sender, "AirPlay")).FontSize(13.5).FontWeight(600).
				TextColor(colInk).SingleLine().MaxWidth(senderMax).Shrink(1).MinWidth(0)
			if !compact {
				ui.Text(c, "·").FontSize(12.5).TextColor(colFaint).MarginStart(6)
				// Shrink(0): the status line keeps its natural width and the
				// sender yields first (ellipsized) when the capsule is tight.
				ui.Text(c, meta).Font(fontMono).FontSize(12.5).TextColor(textColor).
					FontFeatures("tnum").SingleLine().MaxWidth(metaMax).Shrink(0).MarginStart(6)
			}
			vrule(c)

			// Android navigation runs before the sound controls when capsule
			// width allows; narrower windows move it into the More popover.
			if android && !showMore {
				if barBtn("live-back", icons.backArrow, "返回鍵 (Esc)", false, false).KeyShortcuts(0, ui.KeyEscape).Clicked() {
					a.forwardInput(AndroidInput{Kind: "back"})
				}
				if barBtn("live-home", icons.homeIcon, "主畫面", false, false).Clicked() {
					a.forwardInput(AndroidInput{Kind: "home"})
				}
				if barBtn("live-recents", icons.recents, "最近應用", false, false).Clicked() {
					a.forwardInput(AndroidInput{Kind: "appswitch"})
				}
				if barBtn("live-android-rot", icons.rotate, "旋轉裝置", false, false).Clicked() {
					a.forwardInput(AndroidInput{Kind: "rotate"})
				}
				displayOff := a.androidDisplayOffTarget()
				screenTip := "熄屏操控 (Ctrl+O)"
				if displayOff {
					screenTip = "點亮手機螢幕 (Ctrl+O)"
				}
				if barBtn("live-android-screen", icons.screenOff, screenTip, displayOff, false).KeyShortcuts(ui.Ctrl, ui.KeyO).Clicked() {
					a.toggleAndroidDisplay()
				}
				vrule(c)
			}

			// Sound: mute toggle and a slim volume slider.
			muteIcon := icons.volume
			muteTip := "靜音 (M)"
			if a.prefs.Muted {
				muteIcon, muteTip = icons.mute, "恢復聲音 (M)"
			}
			var muteBtn ui.Element
			muteBtn = barBtn("live-mute", muteIcon, muteTip, a.prefs.Muted, false).KeyShortcuts(0, ui.KeyM)
			if a.focusLiveBar {
				a.focusLiveBar = false
				// Programmatic Focus does not mark the focus keyboard-visible;
				// hold the bar open until focus leaves it or the bar hides.
				a.barKeyboardHold = true
				muteBtn.Focus()
			}
			if muteBtn.Clicked() {
				a.toggleMute()
			}
			vol := a.prefs.Volume
			if a.prefs.Muted {
				vol = 0
			}
			if sliderControl(c, "live-vol", &vol, 0, 1, "音量").Width(sliderW).MarginX(2).Changed() {
				next := a.prefs
				next.Volume = vol
				next.Muted = vol <= 0.001
				a.savePrefs(next)
			}
			vrule(c)

			// Picture: snapshot plus the display-adjustment menu. An audio-only
			// session has no picture, so snapshot is disabled while the menu
			// stays clickable so the HUD remains toggleable alongside audio
			// buffer metrics.
			if !compact {
				snap := barBtn("live-snap", icons.camera, "截圖 (Ctrl+S)", false, false).KeyShortcuts(ui.Ctrl, ui.KeyS)
				if media {
					// DimDisabled(false): colFaint is the authored disabled ink;
					// mygo's default half-opacity fade would halve it to ~2.3:1.
					snap.Disabled(true).DimDisabled(false).TextColor(colFaint)
				}
				if snap.Clicked() {
					a.takeSnapshot()
				}
				if !showMore {
					switch {
					case recActive:
						if noteBarFocus(barRecordButton(c, "live-rec", recIcon, recClock, recLabel, recTip, true, iconPad)).Clicked() {
							a.toggleRecording()
						}
					case recConverting:
						if noteBarFocus(barRecordButton(c, "live-rec", recIcon, "轉換中", recLabel, recTip, false, iconPad)).Clicked() {
							a.toggleRecording()
						}
					default:
						if barBtn("live-rec", recIcon, recTip, false, false).Clicked() {
							a.toggleRecording()
						}
					}
				}
			}
			videoTransformed := !media && (a.quarterTurns%4 != 0 || a.prefs.FlipHorizontal || a.prefs.FillViewport)
			dispBtn = noteBarFocus(iconCaretButton(c, "live-display", icons.display, "畫面調整", a.displayMenuOpen || videoTransformed || a.prefs.ShowHud, iconPad))
			dispBtn.Role(ui.RoleMenuButton).Expanded(a.displayMenuOpen).HasPopup(ui.PopupMenu)
			if dispBtn.Clicked() || !a.displayMenuOpen && dispBtn.Shortcut(0, ui.KeyDown) {
				a.displayMenuOpen = !a.displayMenuOpen
				a.moreMenuOpen = false
			}
			vrule(c)

			// Window: pin and full screen.
			if !compact {
				if barBtn("live-pin", icons.pin, pinLabel(a.alwaysOnTop), a.alwaysOnTop, false).KeyShortcuts(ui.Ctrl, ui.KeyT).Clicked() {
					a.toggleAlwaysOnTop()
					if a.alwaysOnTop {
						a.pendingToast = "視窗已置頂"
					} else {
						a.pendingToast = "已取消視窗置頂"
					}
				}
			}
			if barBtn("live-fs", icons.fullscreen, fullscreenLabel(a.fullscreen), a.fullscreen, false).KeyShortcuts(0, ui.KeyF11).Clicked() {
				a.toggleFullScreen()
			}
			vrule(c)

			if !compact {
				if barBtn("live-logs", icons.logs, "日誌 (Ctrl+L)", false, false).KeyShortcuts(ui.Ctrl, ui.KeyL).Clicked() {
					a.openLogs()
				}
			}
			if barBtn("live-settings", icons.settings, "設定 (Ctrl+K)", false, false).KeyShortcuts(ui.Ctrl, ui.KeyK).Clicked() {
				a.openSettings()
			}
			if barBtn("live-hide", icons.hide, "隱藏工具列 (B)", false, false).KeyShortcuts(0, ui.KeyB).Clicked() {
				a.hideLiveBar()
				c.After(time.Millisecond)
			}
			if showMore {
				moreBtn = barBtn("live-more", icons.more, "更多", a.moreMenuOpen, false)
				moreBtn.Role(ui.RoleMenuButton).Expanded(a.moreMenuOpen).HasPopup(ui.PopupMenu)
				if moreBtn.Clicked() || !a.moreMenuOpen && moreBtn.Shortcut(0, ui.KeyDown) {
					a.moreMenuOpen = !a.moreMenuOpen
					a.displayMenuOpen = false
				}
			}
			if barBtn("live-disc", icons.power, "中斷連線 (Ctrl+D)", false, true).KeyShortcuts(ui.Ctrl, ui.KeyD).Clicked() {
				a.disconnect()
			}
		})
		a.barHovered = bar.Hovered()
		a.barFocused = bar.FocusWithin() && (barHasKeyboardFocus || a.barKeyboardHold || a.lastInputWasKey)
		if a.barHovered || a.barFocused {
			a.barLastMove = c.Now()
		}
	})

	// The display menu: rotation, flip, fill, and HUD toggle. Opening it moves
	// the keyboard focus to its first enabled item; Tab closes it and gives the
	// focus back to the trigger, as a menu of the system does.
	ui.PopoverBase(c, dispBtn, &a.displayMenuOpen, func(panel ui.Element) {
		menuPanel(panel)
		panel.Width(232).ZIndex(240)
		if panel.Shortcut(0, ui.KeyTab) || panel.Shortcut(ui.Shift, ui.KeyTab) {
			a.displayMenuOpen = false
			a.barKeyboardHold = true
		}
		var first ui.Element
		pick := func(row ui.Element, disabled bool) {
			if !first.Valid() && !disabled {
				first = row
			}
		}
		panel.Children(func() {
			pick(menuItem(c, "menu-rot", icons.rotate, "旋轉 90°", "R", false, a.quarterTurns%4 != 0, false, media, func() {
				a.displayMenuOpen = false
				a.rotateRight()
			}), media)
			pick(menuItem(c, "menu-flip", icons.flip, "水平翻轉", "H", true, a.prefs.FlipHorizontal, false, media, func() {
				a.displayMenuOpen = false
				a.toggleFlip()
			}), media)
			pick(menuItem(c, "menu-fill", icons.fill, "填滿視窗", "Z", true, a.prefs.FillViewport, false, media, func() {
				a.displayMenuOpen = false
				a.toggleFill()
			}), media)
			ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(4)
			pick(menuItem(c, "menu-hud", icons.hud, "效能 HUD", "I", true, a.prefs.ShowHud, false, false, func() {
				a.displayMenuOpen = false
				a.toggleHud()
			}), false)
		})
		if a.displayMenuOpen && first.Valid() {
			first.AutoFocus()
		}
	})

	// Compact / narrow-Android overflow menu keeps every control reachable.
	ui.PopoverBase(c, moreBtn, &a.moreMenuOpen, func(panel ui.Element) {
		menuPanel(panel)
		panel.Width(216).ZIndex(240)
		if panel.Shortcut(0, ui.KeyTab) || panel.Shortcut(ui.Shift, ui.KeyTab) {
			a.moreMenuOpen = false
			a.barKeyboardHold = true
		}
		var first ui.Element
		pick := func(row ui.Element, disabled bool) {
			if !first.Valid() && !disabled {
				first = row
			}
		}
		panel.Children(func() {
			if android {
				pick(menuItem(c, "more-back", icons.backArrow, "返回鍵", "Esc", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "back"})
				}), false)
				pick(menuItem(c, "more-home", icons.homeIcon, "主畫面", "", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "home"})
				}), false)
				pick(menuItem(c, "more-recents", icons.recents, "最近應用", "", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "appswitch"})
				}), false)
				pick(menuItem(c, "more-rot", icons.rotate, "旋轉裝置", "", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.forwardInput(AndroidInput{Kind: "rotate"})
				}), false)
				displayOff := a.androidDisplayOffTarget()
				screenLabel := "熄屏操控"
				if displayOff {
					screenLabel = "點亮手機螢幕"
				}
				pick(menuItem(c, "more-screen", icons.screenOff, screenLabel, "Ctrl+O", false, displayOff, false, false, func() {
					a.moreMenuOpen = false
					a.toggleAndroidDisplay()
				}), false)
				pick(menuItem(c, "more-text", icons.keyboard, "輸入文字…", "F2", false, false, false, false, func() {
					a.moreMenuOpen = false
					a.showAndroidText = true
					a.androidTextDraft = ""
				}), false)
				pick(menuItem(c, "more-rec", recIcon, recMenuLabel, "Ctrl+R", false, recActive, false, false, func() {
					a.moreMenuOpen = false
					a.toggleRecording()
				}), false)
				if compact {
					ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(4)
				}
			}
			if compact {
				pick(menuItem(c, "more-snap", icons.camera, "截圖", "Ctrl+S", false, false, false, media, func() {
					a.moreMenuOpen = false
					a.takeSnapshot()
				}), media)
				if !android {
					pick(menuItem(c, "more-rec", recIcon, recMenuLabel, "Ctrl+R", false, recActive, false, false, func() {
						a.moreMenuOpen = false
						a.toggleRecording()
					}), false)
				}
				pick(menuItem(c, "more-clean", icons.display, "純畫面視窗（OBS）", "", false, a.cleanWindowOpen(), false, false, func() {
					a.moreMenuOpen = false
					a.toggleCleanWindow()
				}), false)
				pick(menuItem(c, "more-pin", icons.pin, pinLabel(a.alwaysOnTop), "Ctrl+T", false, a.alwaysOnTop, false, false, func() {
					a.moreMenuOpen = false
					a.toggleAlwaysOnTop()
				}), false)
				pick(menuItem(c, "more-logs", icons.logs, "日誌", "Ctrl+L", false, false, false, false, func() {
					moreBtn.Focus()
					a.moreMenuOpen = false
					a.openLogs()
				}), false)
				pick(menuItem(c, "more-help", icons.help, "快捷鍵一覽", "F1", false, false, false, false, func() {
					moreBtn.Focus()
					a.moreMenuOpen = false
					a.openShortcuts()
				}), false)
			}
		})
		if a.moreMenuOpen && first.Valid() {
			first.AutoFocus()
		}
	})
}

// hudMetric is one telemetry line of the HUD: its label and reading over a
// meter that spans the card's full width.
func hudMetric(c *ui.Context, label, text string, value, hi float64, levels *ui.MeterLevels) {
	ui.Column(c).FillWidth().Gap(3).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Text(c, label).FontSize(12.5).TextColor(colMuted)
			ui.Spacer(c)
			ui.Text(c, text).Font(fontMono).FontSize(12.5).TextColor(colInk).FontFeatures("tnum")
		})
		ui.Meter(c, value, 0, hi, levels).FillWidth().Height(4.5).Background(colWell).Label(label)
	})
}

// barRecordButton draws the expanded live-rec toolbar pill while a recording
// runs (seal-red stop button + mono elapsed clock) or converts to MP4
// (accent-tinted status pill + "轉換中"). Its height matches iconButtonSized
// at the same iconPad so starting or stopping a recording never shifts the
// capsule vertically, while Tooltip and Label preserve the control's full
// accessible name.
func barRecordButton(c *ui.Context, key any, ic *ui.SVG, text, label, tip string, active bool, iconPad float32) ui.Element {
	h := 18 + iconPad*2
	b := pressable(ui.ButtonBase(c.Key(key)).Height(h).PaddingX(iconPad+2).Gap(5).Radius(radiusIcon).Shrink(0), 0.92)
	hov := progress(b, "hover", b.Hovered(), fadeMotion)
	fg := colAccentInk
	textFont := fontMono
	if active {
		// Darken slightly on hover/press so colAccentInk stays >= 4.5:1 over
		// colAccentFill in both light and dark palettes.
		bg := colAccentFill.Mix(ui.Hex("#000000"), 0.12*hov)
		if b.Pressed() {
			bg = colAccentFill.Mix(ui.Hex("#000000"), 0.20)
		}
		b.Background(bg).TextColor(fg)
	} else {
		fg = colWarn
		textFont = fontText
		b.Background(colWarn.Alpha(0.10+0.06*hov)).
			Border(1, colWarn.Alpha(0.35)).TextColor(fg)
		if b.Pressed() {
			b.Background(colWarn.Alpha(0.18))
		}
	}
	b.Tooltip(tip)
	b.Label(label)
	b.Children(func() {
		ui.Icon(c, ic).Width(16).Height(16)
		ui.Text(c, text).Font(textFont).FontSize(12.5).FontWeight(600).
			TextColor(fg).FontFeatures("tnum").SingleLine()
	})
	return b
}

// buildRecordBadge draws the persistent recording indicator over the picture:
// while recording, a seal-red REC clock stamp joined to the live file size (and
// file name on normal windows) on an opaque paper strip; while converting to
// MP4, a calmer amber-dotted "轉換為 MP4…" card with size and target file name.
// IgnoreInput keeps the whole subtree — not just the outer box — out of
// hit-testing and focus, so the card never blocks the video, an AirPlay
// double-click or Android touches beneath it, while assistive technology still
// reads every value. It takes the other bottom corner when the HUD occupies
// bottom-right.
func (a *mirrpaneApp) buildRecordBadge(c *ui.Context, rec *RecordingState) {
	viewW, _ := c.Size()
	shell := ui.Box(c).Absolute().Bottom(14).IgnoreInput(true).ZIndex(45)
	if a.prefs.ShowHud && a.prefs.HudCorner == "bottomRight" {
		shell.Left(14)
	} else {
		shell.Right(14)
	}
	base := ""
	if rec.Path != "" {
		base = filepath.Base(rec.Path)
	}
	showName := base != "" && viewW >= 720
	shell.Radius(radiusMenu).Shadow(0, 8, 22, 0, colShadow)

	shell.Children(func() {
		if rec.Converting {
			ui.Column(c).Radius(radiusMenu).Background(colOverlayBg).
				Border(1, colWarn.Alpha(0.45)).AlignItems(ui.Stretch).Clip().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(7).Padding(6, 10).Children(func() {
						statusDot(c, colWarn, 7)
						ui.Text(c, "轉換為 MP4…").
							FontSize(12.5).FontWeight(600).TextColor(colInk).SingleLine()
					})
					if rec.Bytes > 0 {
						ui.Box(c).Width(1).Height(14).Background(colHairline)
						ui.Box(c).Padding(6, 10).Children(func() {
							ui.Text(c, formatRecordBytes(rec.Bytes)).
								Font(fontMono).FontSize(12.5).TextColor(colMuted).
								FontFeatures("tnum").SingleLine()
						})
					}
				})
				if showName {
					ui.Box(c).FillWidth().Height(1).Background(colHairline)
					ui.Box(c).Padding(4, 10).Background(colPanel).Children(func() {
						ui.Text(c, base).Font(fontMono).FontSize(12.5).
							TextColor(colMuted).SingleLine().TruncateMiddle().MaxWidth(240)
					})
				}
			})
			return
		}

		ui.Column(c).Radius(radiusMenu).Background(colOverlayBg).
			Border(1, colModalBorder).AlignItems(ui.Stretch).Clip().Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(7).Padding(6, 10).
					Background(colAccentFill).Children(func() {
					statusDot(c, colAccentInk, 7)
					ui.Text(c, "REC "+formatRecordClock(rec.ElapsedMs)).
						Font(fontMono).FontSize(12.5).FontWeight(600).
						TextColor(colAccentInk).FontFeatures("tnum").SingleLine()
				})
				ui.Box(c).Padding(6, 11).Children(func() {
					ui.Text(c, formatRecordBytes(rec.Bytes)).
						Font(fontMono).FontSize(12.5).FontWeight(500).
						TextColor(colInk).FontFeatures("tnum").SingleLine()
				})
			})
			if showName {
				ui.Box(c).FillWidth().Height(1).Background(colHairline)
				ui.Box(c).Padding(4, 10).Background(colPanel).Children(func() {
					ui.Text(c, base).Font(fontMono).FontSize(12.5).
						TextColor(colMuted).SingleLine().TruncateMiddle().MaxWidth(240)
				})
			}
		})
	})
}

func (a *mirrpaneApp) buildHudOverlay(c *ui.Context, st *ReceiverState, showBar bool) {
	bw, bh := a.bitmap.Size()
	w, h := st.Width, st.Height
	if w <= 0 || h <= 0 {
		w, h = bw, bh
	}
	fps := st.FPS
	if fps <= 0 {
		fps = a.uiFPS
	}
	media := audioOnly(st)

	// Position all four corners in the view's logical coordinates. The bar's
	// visibility decides the top offset, so an interrupted stream that hides
	// the bar cannot leave the HUD floating too low, and an open display menu
	// cannot cover a top-right HUD.
	// The card is shorter when an audio-only session hides the video metrics.
	// These are the measured outer heights (border and padding included) at
	// the 12.5 DIP type floor; the bottom corners anchor to the edge with
	// Bottom(14) and do not depend on them, only the top-right menu fit check
	// does. Update them when a HUD row or size changes
	// (TestHudBottomCornersSitOnTheEdge measures the rendered card).
	cardH := float32(170)
	if media {
		cardH = 75
	}
	_, viewH := c.Size()
	topPad := float32(74) // clear the centered capsule
	if !showBar {
		topPad = 14
	}
	bottomCorner := a.prefs.HudCorner != "topLeft" && a.prefs.HudCorner != "topRight"
	top := topPad
	// More can contain up to nine rows on compact Android layouts, which can
	// overlap any corner. Stand down until it closes rather than assuming the
	// shorter display menu's height. Display only has four rows.
	if a.moreMenuOpen {
		return
	}
	if a.displayMenuOpen && a.prefs.HudCorner == "topRight" {
		// The open menu owns the top-right corner: step the HUD below it, or,
		// when the window is too short to hold both, stand the HUD down for
		// the frames the menu is open. cardH is the measured card height, used
		// only for this fit check; bottom corners anchor to the edge instead.
		if shifted := top + 220; shifted+cardH+14 <= viewH {
			top = shifted
		} else {
			return
		}
	}

	// IgnoreInput, not PassThrough: PassThrough lets the pointer through the
	// box itself only, not through its children, so a HUD over the picture was
	// a dead zone for double-click-to-fullscreen and Android touches. The HUD
	// holds no controls, and IgnoreInput keeps its text in the a11y tree.
	shell := ui.Box(c).Absolute().Width(288).IgnoreInput(true).
		Radius(radiusCard).
		Shadow(0, 10, 30, 0, colShadow).ZIndex(50)
	if bottomCorner {
		// Anchored to the bottom edge, so the card sits 14 DIP from it whatever
		// its content height turns out to be.
		shell.Bottom(14)
	} else {
		shell.Top(top)
	}
	if a.prefs.HudCorner == "topRight" || a.prefs.HudCorner == "bottomRight" {
		shell.Right(14)
	} else {
		shell.Left(14)
	}
	shell.Children(func() {
		ui.Column(c).FillWidth().PassThrough().Padding(12, 14).Gap(8).Radius(radiusCard).
			Background(colHudBg).Border(1, colModalBorder).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
				statusDot(c, colOK, 6)
				ui.Text(c, "效能 HUD").FontSize(12.5).Bold().TextColor(colMuted).LetterSpacing(0.6)
				ui.Spacer(c)
				detail := fmt.Sprintf("%d × %d", w, h)
				if media {
					detail = "AAC-ELD 48kHz"
				}
				ui.Text(c, detail).Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
			})
			if !media {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
					ui.Textf(c, "%.1f", fps).Font(fontMono).FontSize(26).Bold().TextColor(colInk).FontFeatures("tnum")
					ui.Text(c, "fps").FontSize(12.5).TextColor(colMuted)
					ui.Spacer(c)
					uiFPS := "UI —"
					if a.uiFPS >= 0.5 {
						uiFPS = fmt.Sprintf("UI %.0f", a.uiFPS)
					}
					ui.Text(c, uiFPS).Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
				})
				hudMetric(c, "解碼延遲",
					fmt.Sprintf("%.1f / p95 %.1f ms", st.DecodeAvgMs, st.DecodeP95Ms),
					st.DecodeP95Ms, 16.7, &ui.MeterLevels{Warning: 12, Critical: 16.7})
			}
			hudMetric(c, "音訊緩衝",
				fmt.Sprintf("%.0f ms · 欠載 %d", st.AudioOccupancy, st.AudioUnderruns),
				st.AudioOccupancy, 200, &ui.MeterLevels{Warning: 140, Critical: 180})
			if !media {
				ui.Textf(c, "落後 %d 幀 · 丟棄 %d 幀", st.LagFrames, st.Dropped).
					Font(fontMono).FontSize(12.5).TextColor(colFaint).FontFeatures("tnum").SingleLine()
			}
		})
	})
}

// failedTitle names a PhaseFailed screen: a receiver that never started says
// 啟動失敗, one that died or stopped answering after it was serving says
// 接收器中斷.
func (a *mirrpaneApp) failedTitle() string {
	if a.snap.Runtime {
		return "接收器中斷"
	}
	return "啟動失敗"
}

func (a *mirrpaneApp) buildFailedScreen(c *ui.Context) {
	portHint := strings.Contains(a.snap.Error, "7000") || strings.Contains(a.snap.Error, "連接埠")
	// The title names the failure; keep only the cause here.
	errText := strings.TrimPrefix(nonEmpty(a.snap.Error, "未知錯誤"), "無法啟動接收器：")
	if errText == "接收器無法啟動" {
		errText = "未收到錯誤細節"
	}

	a.idleShell(c, colDanger, nil, func(availW, innerW float32) {
		cardW := min(float32(660), innerW)
		logH := float32(210)
		if len(a.logLines) == 0 {
			logH = 84
		}
		ui.Column(c).Width(cardW).Gap(16).AlignItems(ui.Start).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Width(52).Height(52).Radius(radiusModal).Background(colDanger.Alpha(0.10)).
					Border(1, colDanger.Alpha(0.40)).
					Center().Shrink(0).Children(func() {
					ui.Icon(c, icons.alert).Width(24).Height(24).TextColor(colDanger)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
					ui.Text(c, a.failedTitle()).Font(fontDisplay).FontSize(24).Bold().TextColor(colInk)
					ui.Text(c, errText).FontSize(13).TextColor(colMuted)
				})
			})
			if portHint {
				ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Padding(10, 13).Radius(radiusControl).
					Background(colWarn.Alpha(0.10)).Border(1, colWarn.Alpha(0.30)).Children(func() {
					ui.Icon(c, icons.alert).Width(16).Height(16).TextColor(colWarn)
					ui.Text(c, "提示：請關閉其他 AirPlay 接收程式，或檢查防火牆的 7000 連接埠").
						FontSize(12.5).TextColor(colWarn).Grow(1)
				})
			}

			card(c, cardW).Padding(18).Gap(12).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Icon(c, icons.logs).Width(15).Height(15).TextColor(colMuted)
					ui.Text(c, "airplayd.log 近期內容").FontSize(12.5).Bold().TextColor(colInk)
					ui.Spacer(c)
					if softButton(c, "fail-refresh-log", icons.refresh, "重新整理", false, func() {
						a.logLines = a.sidecar.LogTail(24)
					}) {
					}
				})
				if a.failLogScroll.Y >= a.failLogScroll.MaxY {
					a.failLogScroll.Y = math.MaxFloat32
				}
				ui.Scroll(c).Height(logH).FillWidth().Padding(12).Radius(radiusMenu).
					Background(colWell).Border(1, colHairline).TrackScroll(&a.failLogScroll).Children(func() {
					if len(a.logLines) == 0 {
						ui.Text(c, "（目前沒有日誌記錄）").Font(fontMono).FontSize(12.5).TextColor(colFaint)
					} else {
						for i, line := range a.logLines {
							ui.Text(c.Key(i), line).Font(fontMono).FontSize(12.5).
								TextColor(colMuted)
						}
					}
				})
			})

			ui.Row(c).Gap(10).Wrap().Children(func() {
				softButton(c, "fail-open-dir", icons.folder, "開啟程式資料夾", false, a.openInstallDir)
				softButton(c, "fail-diag", icons.logs, "匯出診斷包", false, a.exportDiagnostics)
				softButton(c, "fail-logs", icons.logs, "完整日誌", false, a.openLogs)
				if failNeedsConfigRepair(a.snap.Error) && !a.failRepairConfirm {
					softButton(c, "fail-repair", icons.refresh, "備份並重建設定", true, func() {
						a.failRepairConfirm = true
					})
				}
				primaryButton(c, "fail-retry", icons.refresh, "重試", func() {
					a.restartReceiver(nil, "")
				})
			})
			if a.failRepairConfirm && failNeedsConfigRepair(a.snap.Error) {
				well(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
					ui.Text(c, "設定檔無法解析。確定要將損壞的設定檔改名備份，重建接收器設定與配對身分？所有裝置需要重新配對，原檔會保留在 config 資料夾。").
						FontSize(12.5).TextColor(colDanger)
					ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
						softButton(c, "fail-repair-cancel", nil, "取消", false, func() { a.failRepairConfirm = false })
						softButton(c, "fail-repair-confirm", icons.refresh, "確認備份並重建", true, func() {
							a.failRepairConfirm = false
							if err := repairConfigFiles(a.installDir); err != nil {
								a.pendingToast = "備份設定檔失敗：" + err.Error()
								return
							}
							a.restartReceiver(nil, "已備份損壞的設定，接收器已重建")
						})
					})
				})
			}
		})
	})
}

// refreshTrustedSenders loads the receiver's trusted-device list on a worker.
func (a *mirrpaneApp) refreshTrustedSenders() {
	if a.demo {
		a.trustedLoaded = true
		a.trustedSenders = nil
		a.trustedErr = "預覽模式無法讀取信任裝置"
		return
	}
	if a.trustedLoading {
		return
	}
	a.trustedLoading = true
	a.trustedErr = ""
	go func() {
		senders, err := a.sidecar.TrustedSenders()
		a.dispatchUI(func() {
			a.trustedLoading = false
			a.trustedLoaded = true
			if err != nil {
				a.trustedErr = "讀取已信任裝置失敗：" + err.Error()
				return
			}
			a.trustedSenders = senders
		})
	}()
}

func (a *mirrpaneApp) revokeTrustedSender(fp string) {
	a.trustedConfirmFP = ""
	go func() {
		if err := a.sidecar.RevokeTrustedSender(fp); err != nil {
			a.toastAsync("移除已信任裝置失敗：" + err.Error())
			return
		}
		a.toastAsync("已移除已信任裝置")
		a.dispatchUI(a.refreshTrustedSenders)
	}()
}

// friendlyTrustTime formats an RFC3339 last-seen time in local time; malformed
// values are returned clipped.
func friendlyTrustTime(raw string) string {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Local().Format("2006-01-02 15:04")
	}
	if len(raw) > 16 {
		return raw[:16]
	}
	return raw
}

// runSelfCheck executes the read-only environment check on a worker and
// publishes the report to the System tab.
func (a *mirrpaneApp) runSelfCheck() {
	if a.selfCheckBusy {
		return
	}
	a.selfCheckBusy = true
	dir := a.installDir
	go func() {
		report := airplayd.SelfCheck(airplayd.SelfCheckOptions{InstallDir: dir})
		a.dispatchUI(func() {
			a.selfCheckBusy = false
			a.selfCheckReport = &report
		})
	}()
}

// failNeedsConfigRepair reports a startup failure caused by a malformed
// config.json or trusted_senders.json, where offering a backup-and-rebuild is
// useful; unrelated failures keep only the retry action.
func failNeedsConfigRepair(msg string) bool {
	return strings.Contains(msg, "config: parse") || strings.Contains(msg, "trust: parse")
}

// repairConfigFiles renames damaged config files aside with a timestamp so no
// data is destroyed, allowing the next receiver start to create fresh files.
func repairConfigFiles(installDir string) error {
	stamp := time.Now().Format("20060102-150405")
	dir := filepath.Join(installDir, "config")
	for _, name := range []string{"config.json", "trusted_senders.json", "ui_prefs.json"} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		backup := path + ".corrupt-" + stamp
		if err := os.Rename(path, backup); err != nil {
			return err
		}
	}
	return nil
}

// androidKeyMap lists the editing and navigation keys forwarded to Android.
// Letters stay with the app's shortcuts; typing text is handled separately.
var androidKeyMap = []struct {
	key  ui.Key
	code int
}{
	{ui.KeyTab, 61}, {ui.KeyBackspace, 67}, {ui.KeyEnter, 66}, {ui.KeyDelete, 112},
	{ui.KeyLeft, 21}, {ui.KeyRight, 22}, {ui.KeyUp, 19}, {ui.KeyDown, 20},
}

// forwardAndroidKeys sends editing and navigation keys to an Android device,
// including auto-repeat and key-up so holding Backspace or an arrow moves like
// a real keyboard. MyGo only reports a key-down shortcut while the key is
// pressed; KeysDown tells whether it is still held, so a missing key-up on
// focus loss cannot leave the phone stuck holding the key.
func (a *mirrpaneApp) forwardAndroidKeys(c *ui.Context) {
	if a.androidHeldKeys == nil {
		a.androidHeldKeys = map[ui.Key]bool{}
		a.androidKeyRepeat = map[ui.Key]int{}
	}
	heldNow := map[ui.Key]bool{}
	for _, k := range c.KeysDown() {
		heldNow[k] = true
	}
	for _, p := range androidKeyMap {
		if c.Shortcut(0, p.key) {
			if a.androidHeldKeys[p.key] {
				if c.ShortcutRepeated() {
					a.androidKeyRepeat[p.key]++
				}
			} else {
				a.androidHeldKeys[p.key] = true
				a.androidKeyRepeat[p.key] = 0
			}
			a.forwardInput(AndroidInput{Kind: "key", Action: "down", Keycode: p.code, Repeat: a.androidKeyRepeat[p.key]})
			continue
		}
		if a.androidHeldKeys[p.key] && !heldNow[p.key] {
			delete(a.androidHeldKeys, p.key)
			delete(a.androidKeyRepeat, p.key)
			a.forwardInput(AndroidInput{Kind: "key", Action: "up", Keycode: p.code})
		}
	}
}

// releaseAndroidKeys lifts any key still held on the phone, as when the toolbar
// takes focus, a dialog opens, or the session ends.
func (a *mirrpaneApp) releaseAndroidKeys() {
	if len(a.androidHeldKeys) == 0 {
		return
	}
	for _, p := range androidKeyMap {
		if a.androidHeldKeys[p.key] {
			delete(a.androidHeldKeys, p.key)
			delete(a.androidKeyRepeat, p.key)
			a.forwardInput(AndroidInput{Kind: "key", Action: "up", Keycode: p.code})
		}
	}
}

// androidPoint maps a pointer event in the video surface onto the device's
// pixel grid, undoing the view's rotation and mirror flip.
func (a *mirrpaneApp) androidPoint(x, y float32, c *ui.Context) (int, int, bool) {
	availW, availH := c.Size()
	if availW <= 0 || availH <= 0 {
		// Event handlers run after the frame that built them, when the build
		// context reports 0×0; the live screen's last build recorded its
		// content size, which leaves out the inspector pane a development
		// build shows beside the app, as the window's page area does not.
		availW, availH = a.viewW, a.viewH
	}
	rawW, rawH := a.bitmap.Size()
	return androidMapPoint(x, y, availW, availH, float32(rawW), float32(rawH),
		((a.quarterTurns%4)+4)%4, a.prefs.FlipHorizontal, a.prefs.FillViewport)
}

// androidMapPoint is the pure geometry behind androidPoint, shared with its
// tests: the video is letterboxed (or cover-cropped) into availW×availH, the
// picture may be rotated clockwise by turn quarter turns and mirrored.
func androidMapPoint(x, y, availW, availH, rawW, rawH float32, turn int, flip, fill bool) (int, int, bool) {
	if rawW <= 0 || rawH <= 0 || availW <= 0 || availH <= 0 {
		return 0, 0, false
	}
	turn = ((turn % 4) + 4) % 4
	effW, effH := rawW, rawH
	if turn%2 == 1 {
		effW, effH = effH, effW
	}
	var fit float32
	if fill {
		fit = max32(availW/effW, availH/effH)
	} else {
		fit = min32(availW/effW, availH/effH)
	}
	dispW, dispH := effW*fit, effH*fit
	left, top := (availW-dispW)/2, (availH-dispH)/2
	u := (x - left) / dispW
	v := (y - top) / dispH
	if u < 0 {
		u = 0
	}
	if u > 1 {
		u = 1
	}
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	// Undo the clockwise view rotation the picture is drawn with.
	var iu, iv float32
	switch turn {
	case 1:
		iu, iv = v, 1-u
	case 2:
		iu, iv = 1-u, 1-v
	case 3:
		iu, iv = 1-v, u
	default:
		iu, iv = u, v
	}
	if flip {
		iu = 1 - iu
	}
	dx := int(iu * rawW)
	dy := int(iv * rawH)
	if dx >= int(rawW) {
		dx = int(rawW) - 1
	}
	if dy >= int(rawH) {
		dy = int(rawH) - 1
	}
	if dx < 0 {
		dx = 0
	}
	if dy < 0 {
		dy = 0
	}
	return dx, dy, true
}

// androidPointerEvent converts one pointer event into touch injection.
func (a *mirrpaneApp) androidPointerEvent(ev ui.InputEvent, c *ui.Context) {
	x, y, ok := a.androidPoint(ev.X, ev.Y, c)
	if !ok {
		return
	}
	w, h := a.bitmap.Size()
	action := "move"
	switch ev.Kind {
	case ui.InputPointerDown:
		action = "down"
		a.androidPointer = true
	case ui.InputPointerUp:
		action = "up"
		a.androidPointer = false
	}
	a.forwardInput(AndroidInput{
		Kind: "touch", Action: action, X: x, Y: y, W: w, H: h,
		Pressure: float64(ev.Pressure),
	})
}

// androidScrollEvent forwards a wheel motion as a scrcpy scroll message. The
// API's units run from -16 to 16; a wheel notch is about that much. MyGo's DY
// grows down the content, while Android's vScroll is positive upwards, so the
// sign flips on the way.
func (a *mirrpaneApp) androidScrollEvent(ev ui.InputEvent, c *ui.Context) {
	x, y, ok := a.androidPoint(ev.X, ev.Y, c)
	if !ok {
		return
	}
	w, h := a.bitmap.Size()
	units := func(v float32) float64 {
		v /= 8
		if v > 16 {
			v = 16
		}
		if v < -16 {
			v = -16
		}
		return -float64(v)
	}
	a.forwardInput(AndroidInput{
		Kind: "scroll", X: x, Y: y, W: w, H: h,
		DX: units(ev.DX), DY: units(ev.DY),
	})
}

// adbMissingError reports whether msg is the receiver's missing-adb error
// ("adb: executable not found; set MIRRPANE_ADB or install Android
// platform-tools") and not some other adb failure, so an installed-but-broken
// adb keeps the wireless flow enabled instead of being answered with an
// install hint.
func adbMissingError(msg string) bool {
	return strings.Contains(msg, "executable not found") || strings.Contains(msg, "找不到 adb")
}

// androidDeviceErrorText is what the Android dialog shows when listing devices
// failed. The missing-adb message is translated (and still satisfies
// adbMissingError, so the one-click install controls appear); other errors
// pass through as the receiver reported them.
func androidDeviceErrorText(msg string) string {
	if adbMissingError(msg) {
		return "找不到 adb（Android Platform Tools）"
	}
	return msg
}

// buildAndroidModal lists adb devices and starts a scrcpy session: USB
// devices, and wireless debugging split into first-time pairing and an
// already-paired connection.
func (a *mirrpaneApp) buildAndroidModal(c *ui.Context) {
	a.modalOverlay(c.Key("android-panel"), "Android 裝置", &a.showAndroid, 640, 0, 20, 13, false, func() {
		st := a.androidState()
		active := a.androidActive()
		// Keep the USB and wireless lists current while the dialog is open:
		// the receiver's own state poll does not include adb's device list,
		// so plugging in a phone or allowing USB debugging would otherwise
		// stay invisible until the refresh button is pressed. Poll quickly for
		// the first ten seconds, then back off; pause while minimized/hidden.
		windowHidden := a.win != nil && !a.win.IsDestroyed() && (!a.win.IsVisible() || a.win.IsMinimized())
		if !active && !a.androidLoading && !a.androidBGLoading && !windowHidden {
			poll := 8 * time.Second
			if a.androidPollFastUntil.IsZero() || c.Now().Before(a.androidPollFastUntil) {
				poll = 2 * time.Second
			}
			switch {
			case a.androidPolledAt.IsZero():
				a.androidPolledAt = c.Now()
				if a.androidPollFastUntil.IsZero() {
					a.androidPollFastUntil = c.Now().Add(10 * time.Second)
				}
				c.After(poll)
			case c.Now().Sub(a.androidPolledAt) >= poll:
				a.androidPolledAt = c.Now()
				a.refreshAndroidDevicesQuiet()
			default:
				c.After(poll - c.Now().Sub(a.androidPolledAt) + time.Millisecond)
			}
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.phone).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, "Android 裝置").Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Text(c, "ADB").Font(fontMono).FontSize(12.5).TextColor(colFaint)
			ui.Spacer(c)
			if !active {
				if iconButtonQuiet(c, "android-refresh", icons.refresh, "重新整理裝置", a.androidLoading, false).Clicked() {
					a.androidPollFastUntil = c.Now().Add(10 * time.Second)
					a.androidPolledAt = c.Now()
					a.refreshAndroidDevices()
				}
			}
			if iconButtonQuiet(c, "android-close", icons.close, "關閉 (Esc)", false, false).Clicked() {
				a.showAndroid = false
			}
		})

		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Gap(13).Children(func() {
				if active {
					well(c).FillWidth().Padding(14).Gap(10).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(9).Children(func() {
							if st != nil && st.Phase == "live" {
								statusDot(c, colOK, 8)
								ui.Text(c, "已連線").FontSize(13).Bold().TextColor(colOK)
							} else {
								ui.Spinner(c)
								ui.Text(c, "正在啟動 scrcpy 伺服器…").FontSize(13).Bold().TextColor(colAccentText)
							}
							ui.Spacer(c)
							if st != nil && st.Phase == "live" {
								ui.Textf(c, "%d × %d", st.Width, st.Height).Font(fontMono).
									FontSize(12.5).TextColor(colFaint).FontFeatures("tnum")
							}
						})
						device := ""
						if st != nil {
							device = nonEmpty(st.Device, nonEmpty(st.Model, st.Serial))
						}
						ui.Text(c, nonEmpty(device, "Android 裝置")).Font(fontDisplay).FontSize(16).Bold().TextColor(colInk)
						ui.Text(c, "畫面會顯示在 MirrPane 視窗中；滑鼠與鍵盤會直接操作裝置。").
							FontSize(12.5).TextColor(colMuted)
						ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
							softButton(c, "android-stop", icons.power, "中斷連線", true, a.disconnectAndroid)
						})
					})
					return
				}

				if a.androidConnectErr != "" {
					ui.Column(c).FillWidth().Padding(10, 13).Radius(radiusControl).Gap(8).
						Background(colDanger.Alpha(0.10)).Border(1, colDanger.Alpha(0.30)).Children(func() {
						ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Children(func() {
							ui.Icon(c, icons.alert).Width(16).Height(16).TextColor(colDanger)
							ui.Text(c, "Android 連線失敗："+a.androidConnectErr).FontSize(12.5).TextColor(colDanger).Grow(1)
						})
						if a.androidConnectSerial != "" {
							ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
								if softButton(c, "android-retry", icons.refresh, "重試", false, func() {
									if a.androidConnectWireless {
										a.connectAndroidWireless()
									} else {
										a.connectAndroid(a.androidConnectSerial)
									}
								}) {
								}
							})
						}
					})
				}
				adbMissing := adbMissingError(a.androidErr)
				if a.androidErr != "" {
					ui.Column(c).FillWidth().Padding(10, 13).Radius(radiusControl).Gap(8).
						Background(colWarn.Alpha(0.10)).Border(1, colWarn.Alpha(0.30)).Children(func() {
						ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Children(func() {
							ui.Icon(c, icons.alert).Width(16).Height(16).TextColor(colWarn)
							ui.Text(c, a.androidErr).FontSize(12.5).TextColor(colWarn).Grow(1)
						})
						if adbMissing {
							if a.adbInstallBusy {
								ui.Row(c).FillWidth().Gap(9).AlignItems(ui.Center).Children(func() {
									ui.Spinner(c)
									label := "正在下載並安裝 adb…"
									if a.adbInstallPct >= 0 {
										label = fmt.Sprintf("正在下載並安裝 adb… %d%%", a.adbInstallPct)
									}
									ui.Text(c, label).FontSize(12.5).TextColor(colInk)
								})
							} else {
								ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
									if softButton(c, "android-install-adb", icons.external, "一鍵下載並安裝 adb", false, a.installADB) {
									}
									ui.Text(c, "從 Google 下載 platform-tools、驗證校驗碼後安裝到程式資料夾的 platform-tools（約 8 MB）。").
										FontSize(12).TextColor(colMuted).Grow(1)
								})
							}
							const cmd = "winget install --id Google.PlatformTools -e"
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
								ui.Text(c, cmd).Font(fontMono).FontSize(12.5).TextColor(colInk).Grow(1)
								softButton(c, "android-copy-adb", icons.copy, "複製安裝指令", false, func() {
									c.WriteClipboard(cmd)
									c.Toast("已複製安裝指令")
								})
							})
						}
					})
				}

				sectionLabel(c, "USB 裝置")
				well(c).FillWidth().Padding(14).Gap(10).Children(func() {
					sectionLabel(c, "鏡像品質（下次連線生效）")
					sizeIdx := 0
					for i, v := range allowedAndroidMaxSizes {
						if v == a.prefs.AndroidMaxSize {
							sizeIdx = i
						}
					}
					if segmentedControl(c, "android-quality-size", &sizeIdx, "原生解析度", "1080p", "720p").
						Label("Android 鏡像解析度").Changed() {
						next := a.prefs
						next.AndroidMaxSize = allowedAndroidMaxSizes[sizeIdx]
						a.savePrefs(next)
					}
					fpsIdx := 0
					for i, v := range allowedAndroidMaxFPS {
						if v == a.prefs.AndroidMaxFPS {
							fpsIdx = i
						}
					}
					if segmentedControl(c, "android-quality-fps", &fpsIdx, "自動 FPS", "最高 60", "最高 30").
						Label("Android 鏡像影格率").Changed() {
						next := a.prefs
						next.AndroidMaxFPS = allowedAndroidMaxFPS[fpsIdx]
						a.savePrefs(next)
					}
					bitIdx := 0
					for i, v := range allowedAndroidBitRates {
						if v == a.prefs.AndroidBitRate {
							bitIdx = i
						}
					}
					if segmentedControl(c, "android-quality-bitrate", &bitIdx, "預設位元率", "8 Mbps", "4 Mbps", "2 Mbps").
						Label("Android 鏡像位元率").Changed() {
						next := a.prefs
						next.AndroidBitRate = allowedAndroidBitRates[bitIdx]
						a.savePrefs(next)
					}
					ui.Text(c, "降低解析度、FPS 或位元率可減少無線鏡像的頻寬與延遲；Android 錄影直通時會沿用此品質。").
						FontSize(12).TextColor(colMuted)
				})
				ui.Scroll(c).MaxHeight(220).FillWidth().Children(func() {
					ui.Column(c).FillWidth().Gap(7).Children(func() {
						if len(a.androidDevices) == 0 {
							if a.androidLoading {
								ui.Row(c).AlignItems(ui.Center).Gap(9).Children(func() {
									ui.Spinner(c)
									ui.Text(c, "正在偵測裝置…").FontSize(12.5).TextColor(colMuted)
								})
							} else {
								ui.Text(c, "尚未偵測到裝置。請以 USB 連接手機，並在開發人員選項開啟「USB 偵錯」。").
									FontSize(12.5).TextColor(colMuted)
							}
						}
						for _, dev := range a.androidDevices {
							dev := dev
							label, color := androidDeviceLabel(dev.State)
							ui.Row(c).FillWidth().Padding(10, 13).Radius(radiusControl).Gap(11).
								Background(colWell).Border(1, colHairline).AlignItems(ui.Center).Children(func() {
								ui.Icon(c, icons.phone).Width(16).Height(16).TextColor(colMuted)
								ui.Column(c).Grow(1).Gap(1).Children(func() {
									model := nonEmpty(dev.Model, dev.Serial)
									ui.Text(c, model).FontSize(13).FontWeight(600).TextColor(colInk).SingleLine()
									ui.Text(c, dev.Serial).Font(fontMono).FontSize(12.5).
										TextColor(colFaint).FontFeatures("tnum").SingleLine()
								})
								pill(c, label, color)
								btn := pressable(ui.ButtonBase(c.Key("android-connect-"+dev.Serial)).
									Padding(6, 13).Radius(radiusControl), 0.96)
								h := progress(btn, "hover", btn.Hovered() && dev.State == "device", fadeMotion)
								btn.Background(colCardBg.Mix(colSurfaceHi, h)).Border(1, colBorder).
									TextColor(colorIf(dev.State == "device", colInk, colFaint))
								// DimDisabled(false): the explicit colFaint is the disabled
								// ink; mygo's half-opacity fade would halve it.
								btn.Disabled(dev.State != "device").DimDisabled(false)
								btn.Children(func() {
									ui.Text(c, "連線").FontSize(12.5).FontWeight(500)
								})
								if btn.Clicked() && dev.State == "device" {
									a.connectAndroid(dev.Serial)
								}
							})
						}
					})
				})

				well(c).FillWidth().Padding(14).Gap(10).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
						sectionLabel(c, "無線偵錯")
						ui.Spacer(c)
						segmentedControl(c, "android-wireless-mode", &a.androidWirelessTab, "首次配對", "已配對連線").
							Label("無線偵錯方式")
					})
					if a.androidWirelessTab == 0 {
						ui.Text(c, "在手機「開發人員選項 → 無線偵錯 → 使用配對碼配對裝置」取得配對埠與 6 位數配對碼，成功後會自動連線。").
							FontSize(12.5).TextColor(colMuted)
						ui.Row(c).FillWidth().Gap(8).Children(func() {
							ui.TextInput(c.Key("android-addr"), &a.androidAddress).
								Placeholder("配對 IP:連接埠（例 192.168.1.50:37235）").Font(fontMono).FontSize(12.5).Grow(1).Label("Android 配對位址").
								OnSubmit(a.pairAndroidWireless)
							ui.TextInput(c.Key("android-code"), &a.androidPairCode).
								Placeholder("6 位配對碼").Width(124).Label("配對碼").
								OnSubmit(a.pairAndroidWireless)
						})
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.End).Gap(10).Children(func() {
							if a.androidActionBusy != "" {
								ui.Spinner(c)
								ui.Text(c, a.androidActionBusy).FontSize(12.5).TextColor(colMuted)
							}
							if primaryActionButton(c, "android-pair", icons.check, "配對並自動連線", adbMissing || a.androidActionBusy != "") {
								a.pairAndroidWireless()
							}
						})
					} else {
						ui.Text(c, "已配對過的手機：在手機「無線偵錯」主頁查看目前的 IP:連接埠（重開無線偵錯後埠號會改變）。").
							FontSize(12.5).TextColor(colMuted)
						ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
							ui.TextInput(c.Key("android-addr"), &a.androidAddress).
								Placeholder("連線 IP:連接埠（例 192.168.1.50:5555）").Font(fontMono).FontSize(12.5).Grow(1).Label("Android 連線位址").
								OnSubmit(a.connectAndroidWireless)
							if a.androidActionBusy != "" {
								ui.Spinner(c)
								ui.Text(c, a.androidActionBusy).FontSize(12.5).TextColor(colMuted)
							}
							if primaryActionButton(c, "android-wireless", icons.phone, "無線連線", adbMissing || a.androidActionBusy != "") {
								a.connectAndroidWireless()
							}
						})
					}
					if len(a.androidMdns) > 0 {
						ui.Column(c).FillWidth().Gap(5).Children(func() {
							ui.Text(c, "已發現的無線偵錯服務（點選自動切換模式並填入位址）").
								FontSize(12.5).TextColor(colFaint)
							for i, svc := range a.androidMdns {
								if i >= 6 {
									break
								}
								svc := svc
								label, ic := "連線服務", icons.phone
								modeTab := 1
								if svc.Type == mdnsPairingType {
									label, ic = "配對服務", icons.check
									modeTab = 0
								}
								row := pressable(ui.ButtonBase(c.Key("android-mdns-"+svc.Name+"\x00"+svc.Type+"\x00"+svc.Address)).
									FillWidth().Padding(6, 10).Radius(radiusControl).Gap(8).
									AlignItems(ui.Center), 0.98)
								h := progress(row, "hover", row.Hovered(), fadeMotion)
								row.Background(colCardBg.Mix(colSurfaceHi, h)).Border(1, colHairline).TextColor(colMuted)
								row.Children(func() {
									ui.Icon(c, ic).Width(13).Height(13).TextColor(colFaint)
									ui.Text(c, label).FontSize(12.5).TextColor(colFaint).SingleLine()
									ui.Text(c, svc.Address).Font(fontMono).FontSize(12.5).
										FontFeatures("tnum").TextColor(colInk).Grow(1).SingleLine()
									ui.Text(c, "填入").FontSize(12.5).TextColor(colAccentText)
								})
								if row.Clicked() {
									// An explicit pick is the user's choice; later
									// refreshes must not overwrite it.
									a.androidAddress = svc.Address
									a.androidAddressAuto = ""
									a.androidWirelessTab = modeTab
								}
							}
						})
					}
				})
			})
		})
	})
}

// modalOverlay draws a centred modal panel above the app and runs fn inside
// it. Context.Size and element positions both use logical pixels. A height of
// zero lets the panel size itself to its content, up to the window height.
// buildAndroidTextModal is the small composer for sending text to the Android
// device's currently focused field. Short ASCII text is injected as key events;
// other text is sent through the device clipboard with paste=true.
func (a *mirrpaneApp) buildAndroidTextModal(c *ui.Context) {
	a.modalOverlay(c.Key("android-text-panel"), "輸入文字到 Android", &a.showAndroidText, 480, 0, 20, 13, false, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.keyboard).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, "輸入文字到 Android").Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Spacer(c)
			if iconButtonQuiet(c, "android-text-close", icons.close, "關閉 (Esc)", false, false).Clicked() {
				a.showAndroidText = false
			}
		})
		if !a.androidLive() {
			ui.Text(c, "Android 鏡像連線後才能傳送文字。").FontSize(12.5).TextColor(colMuted)
			return
		}
		input := ui.TextInput(c.Key("android-text-input"), &a.androidTextDraft).
			FillWidth().Label("要送到 Android 的文字").
			Placeholder("輸入文字後按 Enter 送出").
			OnSubmit(a.submitAndroidText)
		input.AutoFocus()
		ui.Text(c, "英數字短文字會直接輸入；中文或較長的文字會經手機剪貼簿貼上到目前欄位。").
			FontSize(12).TextColor(colMuted)
		ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
			softButton(c, "android-text-cancel", nil, "取消", false, func() { a.showAndroidText = false })
			primaryButton(c, "android-text-send", icons.check, "送出", a.submitAndroidText)
		})
	})
}

func (a *mirrpaneApp) submitAndroidText() {
	text := a.androidTextDraft
	if text == "" {
		a.pendingToast = "請輸入要送到 Android 的文字"
		return
	}
	if !a.androidLive() {
		a.pendingToast = "Android 鏡像未連線"
		return
	}
	a.showAndroidText = false
	a.androidTextDraft = ""
	a.sendAndroidText(text)
}

func androidTextIsShortASCII(text string) bool {
	if len(text) == 0 || len(text) > 300 {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < 0x20 || text[i] > 0x7e {
			return false
		}
	}
	return true
}

// sendAndroidText routes text to the phone: short printable ASCII through
// INJECT_TEXT, everything else through clipboard SET_CLIPBOARD with paste.
func (a *mirrpaneApp) sendAndroidText(text string) {
	if text == "" {
		return
	}
	if androidTextIsShortASCII(text) {
		a.forwardInput(AndroidInput{Kind: "text", Text: text})
		return
	}
	a.forwardInput(AndroidInput{Kind: "paste", Text: text})
}

func (a *mirrpaneApp) modalOverlay(c *ui.Context, title string, open *bool, width, height, padding, gap float32, clip bool, fn func()) {
	availW, availH := c.Size()
	ui.DialogBase(c, open, func(back, panel ui.Element) {
		back.Background(colScrim)
		panel.Label(title)
		panel.Width(min(width, availW-32))
		if height > 0 {
			panel.Height(min(height, availH-32))
		} else {
			panel.MaxHeight(availH - 32)
		}
		panel.Padding(padding).Gap(gap).Radius(radiusModal).Background(colPanel).
			Border(1, colModalBorder).
			Shadow(0, 26, 64, 0, colShadow)
		if clip {
			panel.Clip()
		}
		fn()
	})
}

func (a *mirrpaneApp) buildLogsModal(c *ui.Context) {
	a.modalOverlay(c.Key("logs-panel"), "接收器日誌", &a.showLogs, 860, 560, 20, 13, false, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.logs).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, "接收器日誌").Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Text(c, filepath.Base(a.sidecar.LogPath())).Font(fontMono).FontSize(12.5).
				TextColor(colFaint).SingleLine().Tooltip(a.sidecar.LogPath())
			ui.Spacer(c)
			if softButton(c, "logs-copy", icons.copy, "複製全部", false, func() {
				if len(a.logLines) == 0 {
					a.logLines = a.sidecar.LogTail(40)
				}
				if len(a.logLines) == 0 {
					c.Toast("目前沒有可複製的日誌")
					return
				}
				// 複製全部 copies the whole recent tail of the log file, not
				// just the lines the dialog happened to load for display.
				text := a.sidecar.LogTailText()
				if text == "" {
					text = strings.Join(a.logLines, "\r\n")
				}
				c.WriteClipboard(text)
				c.Toast("已複製日誌內容")
			}) {
			}
			if iconButtonQuiet(c, "logs-close", icons.close, "關閉 (Esc)", false, false).Clicked() {
				a.showLogs = false
			}
		})
		// The newest lines are at the bottom: follow the end unless the user
		// scrolled up from it.
		if a.logsScroll.Y >= a.logsScroll.MaxY {
			a.logsScroll.Y = math.MaxFloat32
		}
		ui.Scroll(c).Grow(1).FillWidth().Padding(14).Radius(radiusMenu).
			Background(colWell).Border(1, colHairline).TrackScroll(&a.logsScroll).Children(func() {
			ui.Column(c).FillWidth().Gap(2).Children(func() {
				if len(a.logLines) == 0 {
					ui.Text(c, "（目前沒有日誌記錄）").Font(fontMono).FontSize(12.5).TextColor(colFaint)
				} else {
					for i, line := range a.logLines {
						ui.Text(c.Key(i), line).Font(fontMono).FontSize(12.5).
							TextColor(colMuted)
					}
				}
			})
		})
		ui.Text(c, a.sidecar.LogPath()).Font(fontMono).FontSize(12.5).
			TextColor(colFaint).FillWidth()
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			if softButton(c, "logs-refresh", icons.refresh, "重新整理", false, func() {
				a.logLines = a.sidecar.LogTail(40)
			}) {
			}
			if softButton(c, "logs-open-dir", icons.folder, "開啟資料夾", false, func() {
				if err := openFolder(filepath.Dir(a.sidecar.LogPath())); err != nil {
					a.pendingToast = "無法開啟資料夾：" + err.Error()
				}
			}) {
			}
			ui.Spacer(c)
			ui.Textf(c, "%d 行", len(a.logLines)).Font(fontMono).FontSize(12.5).
				TextColor(colFaint).FontFeatures("tnum")
			softButton(c, "logs-done", nil, "關閉", false, func() { a.showLogs = false })
		})
	})
}

// settingsTabNames are the settings dialog's tabs, in order.
var settingsTabNames = []string{"一般", "圖形與解碼", "畫面", "音訊", "錄影與 OBS", "系統"}

var settingsTabHeadTitles = []string{"一般設定", "圖形與解碼", "畫面設定", "音訊設定", "錄影與 OBS 輸出", "系統與視窗"}

var settingsTabIcons = []*ui.SVG{icons.settings, icons.display, icons.image, icons.volume, icons.record, icons.system}

// settingsDirty reports whether the dialog holds restart-required edits.
func (a *mirrpaneApp) settingsDirty() bool {
	return len(a.configDraft.changes(a.initialConfig)) > 0
}

func (a *mirrpaneApp) settingsTabDirty(tab int) bool {
	return a.configDraft.tabDirty(a.initialConfig, tab)
}

// requestCloseSettings closes Settings immediately when clean. While
// restart-required edits remain unsaved, a dismiss (Esc, backdrop, close
// button) only shows the discard confirmation in the footer; only the
// explicit 放棄並關閉 button discards the draft. Dismissals never confirm, so
// a held-down Esc that auto-repeats cannot drop the edits.
func (a *mirrpaneApp) requestCloseSettings() {
	if !a.settingsDirty() {
		a.settingsDiscardConfirm = false
		a.settingsConfirm = ""
		a.showSettings = false
		return
	}
	a.settingsDiscardConfirm = true
	a.showSettings = true
}

// armSettingsConfirm shows a destructive action's inline confirmation and
// scrolls the settings body to the end, so the buttons are on screen even
// when the action sits below the fold. The offset is set directly
// (MaxFloat32 = the end, clamped to the layout that now includes the
// confirmation) — a ScrollTo glide would resolve its target against the
// previous layout's max, which does not know the confirmation yet.
func (a *mirrpaneApp) armSettingsConfirm(kind string) {
	a.settingsConfirm = kind
	a.settingsConfirmTab = a.settingsTab
	a.settingsScroll.Y = math.MaxFloat32
}

// settingsRailHandles bind the settings rail rows across frames so keyboard
// focus moved by the focus group can select the focused tab on the next frame.
var settingsRailHandles = make([]ui.Handle, len(settingsTabNames))

// settingsNavItem is one row of the settings left rail: a rounded tab whose
// selected state lifts onto a surface card with an amber icon.
func settingsNavItem(c *ui.Context, key any, ic *ui.SVG, label string, selected, dirty bool, onClick func()) ui.Element {
	row := railItem(c, key, ic, label, selected, false, func() {
		if dirty {
			ui.Box(c).Width(6).Height(6).Radius(3).Background(colAccent)
		}
	}, onClick)
	// The settings rail is a tab list: each row is a tab whose selected state
	// assistive technology can read (the compact fallback uses ui.Tabs, which
	// already exposes the same).
	row.Role(ui.RoleTab).AccessSelected(selected)
	return row
}

// settingsCard is one section of the settings dialog: a raised sheet on the
// dialog's ground holding a section title and its rows.
func settingsCard(c *ui.Context, build func()) ui.Element {
	return ui.Column(c).FillWidth().Padding(14, 18).Gap(10).Radius(radiusCard).
		Background(colSurface).Border(1, colHairline).
		Shadow(0, 1, 2, 0, colShadowSoft).Children(build)
}

func (a *mirrpaneApp) buildSettingsModal(c *ui.Context) {
	availW, _ := c.Size()
	wide := availW >= 760
	pad, gap := float32(16), float32(12)
	if wide {
		pad, gap = 0, 0
	}

	dialogOpen := a.showSettings
	a.modalOverlay(c.Key("settings-panel"), "設定", &dialogOpen, 920, 768, pad, gap, wide, func() {
		if !dialogOpen {
			a.requestCloseSettings()
			if !a.showSettings {
				return
			}
		}
		dirty := a.settingsDirty()
		if !dirty {
			a.settingsDiscardConfirm = false
		}
		// A pending destructive confirmation belongs to the tab that armed it;
		// any navigation away cancels it, in both the wide rail and the
		// compact tab bar.
		if a.settingsConfirm != "" && a.settingsTab != a.settingsConfirmTab {
			a.settingsConfirm = ""
		}
		if a.settingsTab < 0 || a.settingsTab >= len(settingsTabNames) {
			a.settingsTab = 0
		}

		builder := func() {
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				switch a.settingsTab {
				case 0:
					a.buildSettingsGeneral(c)
				case 1:
					a.buildSettingsGraphics(c)
				case 2:
					a.buildSettingsRender(c)
				case 3:
					a.buildSettingsAudio(c)
				case 4:
					a.buildSettingsRecording(c)
				case 5:
					a.buildSettingsSystem(c)
				}
			})
		}

		renderFooter := func(wideFooter bool) {
			row := ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10)
			if wideFooter {
				row.Padding(10, 24)
			} else {
				row.Padding(8, 0, 0, 0)
			}
			row.Children(func() {
				if a.settingsDiscardConfirm && dirty {
					ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
						statusDot(c, colWarn, 6)
						ui.Text(c, "有未套用的設定變更，確定要放棄嗎？").FontSize(12.5).TextColor(colWarn)
					})
					ui.Spacer(c)
					softButton(c, "set-discard-stay", nil, "繼續編輯", false, func() {
						a.settingsDiscardConfirm = false
					})
					softButton(c, "set-discard-confirm", icons.close, "放棄並關閉", true, func() {
						a.settingsDiscardConfirm = false
						a.settingsConfirm = ""
						a.showSettings = false
					})
					return
				}
				if dirty {
					ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
						statusDot(c, colWarn, 6)
						ui.Text(c, "已修改需重啟的設定").FontSize(12.5).TextColor(colWarn)
					})
				} else {
					ui.Text(c, "即時偏好已自動儲存").FontSize(12.5).TextColor(colFaint)
				}
				ui.Spacer(c)
				if a.settingsTab == 2 {
					if softButton(c, "set-reset-prefs", icons.refresh, "重設畫面偏好", false, a.resetPicturePrefs) {
					}
				}
				if dirty {
					softButton(c, "set-cancel", nil, "放棄變更", false, func() {
						a.settingsDiscardConfirm = false
						a.settingsConfirm = ""
						a.showSettings = false
					})
					primaryButton(c, "set-save", icons.check, "套用並重啟", a.saveConfigAndRestart)
				} else {
					primaryButton(c, "set-done", icons.check, "完成", func() {
						a.settingsConfirm = ""
						a.showSettings = false
					})
				}
			})
		}

		if wide {
			// Arrow keys move keyboard focus inside the rail's focus group;
			// mirror a focus move into the selected tab, as the compact ui.Tabs
			// fallback does. Only a change of focused row selects, so setting
			// settingsTab directly is not overridden by the old focus.
			focusedIdx := -1
			for i := range settingsRailHandles {
				if c.Focused(settingsRailHandles[i]) {
					focusedIdx = i
					break
				}
			}
			if focusedIdx >= 0 {
				if a.settingsRailFocus >= 0 && focusedIdx != a.settingsRailFocus && a.settingsTab != focusedIdx {
					a.settingsTab = focusedIdx
					a.settingsConfirm = ""
				}
				a.settingsRailFocus = focusedIdx
			} else {
				a.settingsRailFocus = -1
			}
			ui.Row(c).Fill().Children(func() {
				// Left rail on the dialog's ground, divided from the body by a hairline.
				ui.Column(c).Width(212).FillHeight().Shrink(0).
					BorderWidth(0, 1, 0, 0).BorderColor(colHairline).
					Padding(20, 14, 18, 14).Gap(16).Children(func() {
					ui.Row(c).Padding(4, 10).Gap(10).AlignItems(ui.Center).Children(func() {
						brandTile(c, 30)
						ui.Text(c, "設定").Font(fontDisplay).FontSize(19).Bold().TextColor(colInk)
					})
					ui.Column(c).FillWidth().Gap(3).Role(ui.RoleTabList).Label("設定分頁").
						FocusGroup(ui.Vertical).Children(func() {
						for i, name := range settingsTabNames {
							idx := i
							tabDirty := a.settingsTabDirty(idx)
							row := settingsNavItem(c, "set-nav-"+strconv.Itoa(i), settingsTabIcons[i], name,
								a.settingsTab == i, tabDirty, func() {
									a.settingsTab = idx
									a.settingsConfirm = ""
								})
							row.Bind(&settingsRailHandles[idx])
						}
					})
					ui.Spacer(c)
					ui.Column(c).FillWidth().Padding(10, 10, 4, 10).Gap(2).Children(func() {
						ui.Text(c, "MirrPane").FontSize(12.5).FontWeight(600).TextColor(colMuted)
						ui.Text(c, "v"+appVersion).Font(fontMono).FontSize(12.5).
							TextColor(colFaint).FontFeatures("tnum")
					})
				})

				// Right body column: header, scrollable cards, footer bar.
				ui.Column(c).Grow(1).FillHeight().Children(func() {
					ui.Row(c).FillWidth().Padding(18, 24, 10, 24).AlignItems(ui.Center).Children(func() {
						ui.Text(c, settingsTabHeadTitles[a.settingsTab]).Font(fontDisplay).
							FontSize(20).FontWeight(600).TextColor(colInk)
						ui.Spacer(c)
						if iconButtonQuiet(c, "set-close", icons.close, "關閉 (Esc)", false, false).Clicked() {
							a.requestCloseSettings()
						}
					})
					ui.Scroll(c).Grow(1).FillWidth().Padding(4, 24, 16, 24).TrackScroll(&a.settingsScroll).Children(builder)
					ui.Box(c).FillWidth().Height(1).Background(colHairline)
					renderFooter(true)
				})
			})
			return
		}

		// Narrow / compact fallback (e.g. 640×420 @ 150%): top tabs keep
		// controls reachable and the footer button visible without clipping.
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.settings).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, "設定").Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Text(c, "v"+appVersion).Font(fontMono).FontSize(12.5).TextColor(colFaint)
			ui.Spacer(c)
			if iconButtonQuiet(c, "set-close", icons.close, "關閉 (Esc)", false, false).Clicked() {
				a.requestCloseSettings()
			}
		})
		ui.Tabs(c.Key("set-tabs"), &a.settingsTab, settingsTabNames...).Label("設定分頁")
		ui.Scroll(c).Grow(1).FillWidth().PaddingEnd(4).Children(builder)
		renderFooter(false)
	})
}

// snapStateVersion is the receiver's AirPlay version for the settings rail.
func (a *mirrpaneApp) snapStateVersion() string {
	if st := a.snap.State; st != nil {
		return st.Version
	}
	return ""
}

// settingRow lays out a labelled setting with its control on the right. The
// description text, when present, is handed to control so the control can
// point at it with DescribedBy: screen readers then read the explanation as
// part of the switch or field rather than as a stray paragraph.
func settingRow(c *ui.Context, label, desc string, control func(desc ui.Element)) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
		var descEl ui.Element
		ui.Column(c).Grow(1).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(colInk)
			if desc != "" {
				descEl = ui.Text(c, desc).FontSize(12.5).TextColor(colMuted)
			}
		})
		control(descEl)
	})
}

// describe links desc to el when the row has a description.
func describe(el, desc ui.Element) ui.Element {
	if desc.Valid() {
		return el.DescribedBy(desc)
	}
	return el
}

// settingRowPath is settingRow for a description that is a filesystem path:
// the path stays on one line and is cut in the middle when it does not fit,
// so the drive and the folder name both stay readable, with the full path as
// its tooltip. A wrapped path would change the row's height with the folder
// name.
func settingRowPath(c *ui.Context, label, desc string, control func(desc ui.Element)) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
		var descEl ui.Element
		ui.Column(c).Grow(1).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(colInk)
			descEl = ui.Text(c, desc).FontSize(12.5).TextColor(colMuted).SingleLine().TruncateMiddle().Tooltip(desc)
		})
		control(descEl)
	})
}

// switchRow is a settingRow with a switch.
func switchRow(c *ui.Context, key any, label, desc string, v *bool) bool {
	changed := false
	settingRow(c, label, desc, func(d ui.Element) {
		if describe(switchControl(c, key, label, v), d).Changed() {
			changed = true
		}
	})
	return changed
}

// selectField is a settingRow with a dropdown.
func selectField(c *ui.Context, key any, label, desc string, value *string, options []string) bool {
	changed := false
	settingRow(c, label, desc, func(d ui.Element) {
		if describe(ui.Select(c.Key(key), value, options).Width(236).Label(label), d).Changed() {
			changed = true
		}
	})
	return changed
}

// segmentedField is a settingRow with a segmented control. The track is
// stretched to the 28 DIP minimum height; the segments stay centred.
func segmentedField(c *ui.Context, key any, label, desc string, idx *int, labels ...string) bool {
	changed := false
	settingRow(c, label, desc, func(d ui.Element) {
		if describe(segmentedControl(c, key, idx, labels...).Label(label), d).Changed() {
			changed = true
		}
	})
	return changed
}

// indexOf returns the index of v in list, or 0.
func indexOf(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return 0
}

func (a *mirrpaneApp) buildSettingsGeneral(c *ui.Context) {
	settingsCard(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			sectionLabel(c, "接收器")
			ui.Spacer(c)
			statusDot(c, colWarn, 6)
			ui.Text(c, "此區變更需按「套用並重啟」生效").FontSize(12.5).TextColor(colWarn).SingleLine()
		})
		settingRow(c, "接收名稱", "", func(ui.Element) {
			ui.TextInput(c.Key("set-name-in"), &a.configDraft.name).Width(236).Label("接收名稱")
		})
		if switchRow(c, "set-approval", "首次連線需人工核准",
			"關閉時，已配對的裝置第一次連線就自動加入信任名單", &a.configDraft.requireApproval) {
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "連線資訊")
		if st := a.snap.State; st != nil {
			ui.Row(c).FillWidth().Gap(16).Wrap().Children(func() {
				compactInfo := func(label, value string) {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, label).FontSize(12.5).TextColor(colMuted).SingleLine()
						ui.Text(c, value).Font(fontMono).FontSize(13).FontWeight(600).TextColor(colInk).FontFeatures("tnum").SingleLine()
					})
				}
				compactInfo("區域網路位址", fmt.Sprintf("%s:%d", nonEmpty(st.IP, "-"), st.Port))
				compactInfo("當前解碼引擎", nonEmpty(st.Decoder, "待機"))
				compactInfo("協定版本", "AirPlay "+nonEmpty(st.Version, "-"))
			})
		} else {
			ui.Text(c, "接收器啟動後會顯示連線資訊。").FontSize(12.5).TextColor(colMuted)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "更新")
		auto := a.prefs.CheckUpdates
		if switchRow(c, "set-update-auto", "自動檢查更新",
			"啟動時與之後每 12 小時向 GitHub Releases 檢查一次", &auto) {
			was := a.prefs.CheckUpdates
			next := a.prefs
			next.CheckUpdates = auto
			a.savePrefs(next)
			if auto && !was {
				// The startup tick already passed without fetching, so re-enabling
				// should not wait for the next 12 h tick.
				a.updateChecking = true
				a.runUpdateCheck(false)
			}
		}
		if appVersion != "dev" {
			beta := a.prefs.BetaUpdates
			if switchRow(c, "set-update-beta", "接收測試版",
				"更新檢查包含 GitHub Pre-release 測試版；關閉時只檢查正式版", &beta) {
				next := a.prefs
				next.BetaUpdates = beta
				a.savePrefs(next)
				a.updateLatest, a.updateAssets, a.updateBody = "", nil, ""
				a.updateCheckedAt = time.Time{}
				if a.prefs.CheckUpdates {
					a.updateChecking = true
					a.runUpdateCheck(false)
				}
			}
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Wrap().Children(func() {
			if v := a.updateOffer(); v != "" {
				statusDot(c, colWarn, 6)
				ui.Textf(c, "有新版本 v%s 可用", v).FontSize(12.5).TextColor(colInk)
				ui.Spacer(c)
				if a.updateDownloading {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Spinner(c)
						ui.Textf(c, "正在下載更新… %d%%", a.updateDownloadPct).FontSize(12.5).TextColor(colMuted)
					})
				} else if _, ok := a.updateInstallerReady(); ok {
					if softButton(c, "set-update-install", icons.check, "下載並安裝", false, a.startUpdateInstall) {
					}
				}
				if softButton(c, "set-update-get", icons.external, "前往下載", false, a.openUpdatePage) {
				}
				if softButton(c, "set-update-skip", nil, "略過此版本", false, func() {
					next := a.prefs
					next.SkippedUpdate = v
					a.savePrefs(next)
				}) {
				}
				if body := releaseNotesExcerpt(a.updateBody); body != "" {
					ui.Text(c, body).FontSize(12).TextColor(colMuted).Grow(1)
				}
			} else {
				if a.updateChecking {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Spinner(c)
						ui.Text(c, "正在檢查更新…").FontSize(12.5).TextColor(colMuted)
					})
				} else {
					ui.Text(c, a.updateStatusText()).FontSize(12.5).TextColor(colMuted)
				}
				ui.Spacer(c)
				if !a.updateChecking {
					if softButton(c, "set-update-now", icons.refresh, "立即檢查", false, a.checkUpdatesNow) {
					}
				}
			}
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, "Android 鏡像")
		keepAwake := a.prefs.AndroidKeepAwake
		if switchRow(c, "set-keep-awake", "連線期間保持手機清醒",
			"鏡像期間避免手機因螢幕逾時休眠；變更於下一次 Android 連線生效", &keepAwake) {
			next := a.prefs
			next.AndroidKeepAwake = keepAwake
			a.savePrefs(next)
		}
		clipSync := a.prefs.AndroidClipboardSync
		if switchRow(c, "set-clip-sync", "同步剪貼簿（電腦 ↔ 手機）",
			"鏡像期間自動同步兩邊的文字剪貼簿；變更於下一次 Android 連線生效", &clipSync) {
			next := a.prefs
			next.AndroidClipboardSync = clipSync
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "維護")
		ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
			if softButton(c, "set-open-shots", icons.image, "截圖資料夾", false, a.openScreenshots) {
			}
			if softButton(c, "set-open-dir", icons.folder, "程式資料夾", false, a.openInstallDir) {
			}
			if softButton(c, "set-reset-trust", icons.close, "清除信任裝置", false, func() {
				a.armSettingsConfirm("reset-trust")
			}) {
			}
			if softButton(c, "set-reset-id", icons.power, "重設配對身分", true, func() {
				a.armSettingsConfirm("reset-id")
			}) {
			}
		})
		if a.settingsConfirm == "reset-trust" {
			well(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
				ui.Text(c, "確定要清除所有已信任的裝置？下次連線時 iPhone / iPad 需重新配對或核准。").
					FontSize(12.5).TextColor(colInk)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
					softButton(c, "set-confirm-cancel", nil, "取消", false, func() { a.settingsConfirm = "" })
					softButton(c, "set-confirm-trust", icons.close, "確認清除", true, func() {
						a.settingsConfirm = ""
						go func() {
							if err := a.sidecar.ResetTrustedSenders(); err != nil {
								a.toastAsync("清除失敗：" + err.Error())
							} else {
								a.toastAsync("已清除所有信任裝置")
							}
						}()
					})
				})
			})
		} else if a.settingsConfirm == "reset-id" {
			well(c).FillWidth().Padding(12, 14).Gap(10).Children(func() {
				ui.Text(c, "確定要重設配對身分？這會刪除接收器金鑰與自訂設定、立即重啟接收器，並讓所有裝置重新配對。").
					FontSize(12.5).TextColor(colDanger)
				ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
					softButton(c, "set-confirm-cancel", nil, "取消", false, func() { a.settingsConfirm = "" })
					softButton(c, "set-confirm-id", icons.power, "確認重設並重啟", true, func() {
						a.settingsConfirm = ""
						if a.restartReceiver(func() error { return ResetIdentity(a.installDir) }, "接收器已重設配對身分") {
							a.showSettings = false
							a.settingsDiscardConfirm = false
						} else {
							a.pendingToast = "接收器正在重新啟動，請稍候再操作"
						}
					})
				})
			})
		}
	})
}

// configOptionLists map the config.json values onto the labels the settings
// dialog offers.
var (
	decoderModes   = []string{"auto", "software"}
	decoderLabels  = []string{"自動（硬體）", "軟體解碼"}
	colorRanges    = []string{"auto", "full", "limited"}
	colorLabels    = []string{"自動", "完整", "有限"}
	scaleFilters   = []string{"fast", "bilinear", "bicubic"}
	scaleLabels    = []string{"快速", "雙線性", "雙三次"}
	audioBuffers   = []string{"low", "balanced", "stable"}
	audioBufLabels = []string{"低延遲", "平衡", "穩定"}
)

func (a *mirrpaneApp) buildSettingsGraphics(c *ui.Context) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Padding(10, 14).Radius(radiusControl).
		Background(colWarn.Alpha(0.08)).Border(1, colWarn.Alpha(0.22)).Children(func() {
		statusDot(c, colWarn, 6)
		ui.Text(c, "這些設定會在接收器重新啟動後生效").FontSize(12.5).TextColor(colWarn)
	})

	settingsCard(c, func() {
		sectionLabel(c, "虛擬顯示器")
		selectField(c, "set-res", "解析度", "",
			&a.configDraft.resKey, resolutionOrder)
		fps := strconv.Itoa(a.configDraft.maxFps)
		fpsIdx := 0
		if fps == "30" {
			fpsIdx = 1
		}
		if segmentedField(c, "set-fps", "宣告幀率上限", "",
			&fpsIdx, "60 fps", "30 fps") {
			if fpsIdx == 1 {
				a.configDraft.maxFps = 30
			} else {
				a.configDraft.maxFps = 60
			}
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "解碼與色彩")
		decIdx := indexOf(decoderModes, a.configDraft.decoderMode)
		if segmentedField(c, "set-dec", "H.264 解碼", "",
			&decIdx, decoderLabels...) {
			a.configDraft.decoderMode = decoderModes[decIdx]
		}
		rangeIdx := indexOf(colorRanges, a.configDraft.colorRange)
		if segmentedField(c, "set-range", "輸入色彩範圍", "",
			&rangeIdx, colorLabels...) {
			a.configDraft.colorRange = colorRanges[rangeIdx]
		}
		filterIdx := indexOf(scaleFilters, a.configDraft.scaleFilter)
		if segmentedField(c, "set-filter", "YUV → RGBA 轉換", "",
			&filterIdx, scaleLabels...) {
			a.configDraft.scaleFilter = scaleFilters[filterIdx]
		}
		settingRow(c, "mDNS 廣播介面", "介面索引（例如 12）或 IPv4（例如 192.168.1.10）；留空自動選擇",
			func(d ui.Element) {
				describe(ui.TextInput(c.Key("set-broadcast-if"), &a.configDraft.broadcastInterface).
					Width(236).Font(fontMono).FontSize(12.5).Label("mDNS 廣播介面").
					Placeholder("自動"), d)
			})
	})
}

func primaryActionButton(c *ui.Context, key string, ic *ui.SVG, label string, disabled bool) bool {
	b := pressable(ui.ButtonBase(c.Key(key)).Padding(8, 16).Radius(radiusControl), 0.96)
	if disabled {
		b.Background(colSurfaceSolid).Border(1, colBorder).TextColor(colMuted).Disabled(true).DimDisabled(false)
	} else {
		h := progress(b, "hover", b.Hovered(), fadeMotion)
		b.Background(colInk.Mix(colInkHover, h)).TextColor(colInkInverse)
	}
	b.Children(func() {
		ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, ic).Width(15).Height(15)
			ui.Text(c, label).FontSize(12.5).Bold().SingleLine()
		})
	})
	return b.Clicked() && !disabled
}

func (a *mirrpaneApp) buildSettingsRender(c *ui.Context) {
	settingsCard(c, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			sectionLabel(c, "外觀")
			ui.Spacer(c)
			statusDot(c, colOK, 6)
			ui.Text(c, "即時生效").FontSize(12.5).TextColor(colOK)
		})
		appearanceIdx := indexOf(allowedAppearances, a.prefs.Appearance)
		if segmentedField(c, "set-appearance", "外觀", "跟隨系統，或固定淺色／深色",
			&appearanceIdx, "跟隨系統", "淺色", "深色") {
			next := a.prefs
			next.Appearance = allowedAppearances[appearanceIdx]
			a.savePrefs(next)
			a.setAppearanceSource(next.Appearance)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "構圖")
		fill := a.prefs.FillViewport
		if switchRow(c, "set-fill", "填滿視窗（Z）", "", &fill) {
			next := a.prefs
			next.FillViewport = fill
			a.savePrefs(next)
		}
		flip := a.prefs.FlipHorizontal
		if switchRow(c, "set-flip", "水平翻轉（H）", "", &flip) {
			next := a.prefs
			next.FlipHorizontal = flip
			a.savePrefs(next)
		}
		quality := samplingChoice(a.prefs.FilterQuality)
		qualityIdx := indexOf(samplingChoices, quality)
		if segmentedField(c, "set-qual", "縮放取樣", "",
			&qualityIdx, samplingChoices...) {
			next := a.prefs
			next.FilterQuality = filterQualityForChoice(samplingChoices[qualityIdx])
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "工具列與 HUD")
		hud := a.prefs.ShowHud
		if switchRow(c, "set-hud", "顯示效能 HUD（I）", "", &hud) {
			next := a.prefs
			next.ShowHud = hud
			a.savePrefs(next)
		}
		cornerIdx := indexOf(allowedHudCorners, a.prefs.HudCorner)
		if segmentedField(c, "set-corner", "HUD 位置", "", &cornerIdx, "左上", "右上", "左下", "右下") {
			next := a.prefs
			next.HudCorner = allowedHudCorners[cornerIdx]
			a.savePrefs(next)
		}
		hideIdx := indexOf([]string{"0", "2", "4"}, strconv.Itoa(a.prefs.BarHideSeconds))
		if segmentedField(c, "set-hide", "工具列自動隱藏", "",
			&hideIdx, "不隱藏", "2 秒", "4 秒") {
			if v, err := strconv.Atoi([]string{"0", "2", "4"}[hideIdx]); err == nil {
				next := a.prefs
				next.BarHideSeconds = v
				a.savePrefs(next)
				if v == 0 {
					// Choosing 不隱藏 brings a hidden toolbar back at once.
					a.showLiveBar()
				}
			}
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "色彩")
		brightness := a.prefs.Brightness
		contrast := a.prefs.Contrast
		saturation := a.prefs.Saturation
		// One compact row of three sliders: the tab fits the dialog without
		// scrolling at 800 px window height.
		ui.Row(c).FillWidth().Gap(16).Children(func() {
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).FillWidth().Children(func() {
					ui.Text(c, "亮度").FontSize(12.5).TextColor(colInk)
					ui.Spacer(c)
					ui.Textf(c, "%+.2f", brightness).Font(fontMono).FontSize(12.5).
						TextColor(colFaint).FontFeatures("tnum")
				})
				if sliderControlAnchored(c, "set-bri", &brightness, -0.3, 0.3, 0.0, "亮度").FillWidth().Changed() {
					next := a.prefs
					next.Brightness = brightness
					a.savePrefs(next)
				}
			})
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).FillWidth().Children(func() {
					ui.Text(c, "對比").FontSize(12.5).TextColor(colInk)
					ui.Spacer(c)
					ui.Textf(c, "%.2f", contrast).Font(fontMono).FontSize(12.5).
						TextColor(colFaint).FontFeatures("tnum")
				})
				if sliderControlAnchored(c, "set-con", &contrast, 0.7, 1.4, 1.0, "對比").FillWidth().Changed() {
					next := a.prefs
					next.Contrast = contrast
					a.savePrefs(next)
				}
			})
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Row(c).FillWidth().Children(func() {
					ui.Text(c, "飽和度").FontSize(12.5).TextColor(colInk)
					ui.Spacer(c)
					ui.Textf(c, "%.2f", saturation).Font(fontMono).FontSize(12.5).
						TextColor(colFaint).FontFeatures("tnum")
				})
				if sliderControlAnchored(c, "set-sat", &saturation, 0.5, 1.5, 1.0, "飽和度").FillWidth().Changed() {
					next := a.prefs
					next.Saturation = saturation
					a.savePrefs(next)
				}
			})
		})
	})
}

// resetPicturePrefs restores the picture preferences to their defaults,
// keeping every preference the render tab does not own (audio, update,
// Android, recording, tray and startup settings), and re-applies the restored
// appearance source immediately.
func (a *mirrpaneApp) resetPicturePrefs() {
	def := DefaultUIPrefs()
	next := a.prefs
	next.Appearance = def.Appearance
	next.FilterQuality = def.FilterQuality
	next.Brightness = def.Brightness
	next.Contrast = def.Contrast
	next.Saturation = def.Saturation
	next.FlipHorizontal = def.FlipHorizontal
	next.FillViewport = def.FillViewport
	next.ShowHud = def.ShowHud
	next.HudCorner = def.HudCorner
	next.BarHideSeconds = def.BarHideSeconds
	a.savePrefs(next)
	a.setAppearanceSource(next.Appearance)
	a.pendingToast = "已重設畫面偏好"
}

// audioDeviceLabel is how the device selector names a choice: the system
// default shows the current default device's name when the receiver knows
// it, and every other entry is the device name itself.
func audioDeviceLabel(name, def string) string {
	if name == "" {
		if def != "" {
			return "系統預設（" + def + "）"
		}
		return "系統預設"
	}
	return name
}

// audioDeviceOptions builds the selector's choices for the current selection.
// A selected device that is no longer present (unplugged since it was chosen)
// stays listed so the selector shows the saved choice instead of snapping to
// the default.
func audioDeviceOptions(devices []string, selected, def string) []string {
	opts := []string{audioDeviceLabel("", def)}
	seen := map[string]bool{"": true}
	for _, d := range devices {
		if !seen[d] {
			seen[d] = true
			opts = append(opts, d)
		}
	}
	if !seen[selected] {
		opts = append(opts, selected)
	}
	return opts
}

// audioDeviceName maps a selector label back to the device name the receiver
// API expects: "" for the system default option.
func audioDeviceName(label, def string) string {
	if label == audioDeviceLabel("", def) {
		return ""
	}
	return label
}

// loadAudioDevices fetches the receiver's playback devices and selection for
// the settings selector. It is a no-op in demo mode.
func (a *mirrpaneApp) loadAudioDevices() {
	if a.demo || a.closed.Load() || a.audioDevicesLoading {
		return
	}
	a.audioDevicesLoading = true
	go func() {
		list, err := a.sidecar.AudioDevices()
		a.dispatchUI(func() {
			a.audioDevicesLoading = false
			if err != nil {
				if errors.Is(err, ErrNotRunning) {
					a.audioDevicesErr = "接收器尚未就緒，請稍候"
				} else {
					a.audioDevicesErr = err.Error()
				}
				return
			}
			a.audioDevicesErr = ""
			a.audioDevices = list.Devices
			a.audioDeviceDefault = list.Default
			a.audioDeviceChoice = list.Selected
			a.audioDevicesLoaded = true
		})
	}()
}

// selectAudioDevice switches the receiver's playback device ("" restores the
// system default) and updates the selector from the receiver's answer.
func (a *mirrpaneApp) selectAudioDevice(name string) {
	if a.demo || a.audioDeviceBusy || a.closed.Load() {
		return
	}
	a.audioDeviceBusy = true
	go func() {
		list, err := a.sidecar.SetAudioDevice(name)
		a.dispatchUI(func() {
			a.audioDeviceBusy = false
			if err != nil {
				if errors.Is(err, ErrNotRunning) {
					a.pendingToast = "接收器尚未就緒，請稍候"
				} else {
					a.pendingToast = "切換音訊輸出裝置失敗：" + err.Error()
				}
				return
			}
			a.audioDevices = list.Devices
			a.audioDeviceDefault = list.Default
			a.audioDeviceChoice = list.Selected
			if list.Selected == "" {
				a.pendingToast = "音訊輸出：" + audioDeviceLabel("", list.Default)
			} else {
				a.pendingToast = "音訊輸出：" + list.Selected
			}
		})
	}()
}

// setSRT turns the receiver's LAN SRT output on or off and reports the
// result on the toast; the settings card follows the polled state.
var srtClientChoices = []int{0, 4, 8, 16}

func indexOfInt(list []int, v int) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return 0
}

// applySRTOptions sends the advanced SRT settings (passphrase, caller limit,
// bind address) together with the current enabled state.
func (a *mirrpaneApp) applySRTOptions(clearPassphrase bool) {
	if a.demo {
		a.toastAsync("預覽模式無法設定 SRT 輸出")
		return
	}
	if a.srtOptionBusy || a.closed.Load() {
		return
	}
	enabled := a.snap.State != nil && a.snap.State.SRTPort > 0
	var pass *string
	switch {
	case clearPassphrase:
		empty := ""
		pass = &empty
	case a.srtPassDraft != "":
		p := a.srtPassDraft
		pass = &p
	}
	maxClients := a.srtMaxChoice
	bind := strings.TrimSpace(a.srtBindDraft)
	a.srtOptionBusy = true
	go func() {
		st, err := a.sidecar.SetSRTOptions(enabled, pass, &maxClients, &bind)
		a.dispatchUI(func() {
			a.srtOptionBusy = false
			if err != nil {
				a.pendingToast = "SRT 選項設定失敗：" + err.Error()
				return
			}
			a.srtPassDraft = ""
			a.srtEncrypted = st.Encrypted
			a.srtMaxClients = st.MaxClients
			a.srtBindAddress = st.BindAddress
			a.srtMaxChoice = st.MaxClients
			a.srtBindDraft = st.BindAddress
			a.pendingToast = "已套用 SRT 選項"
		})
	}()
}

func (a *mirrpaneApp) setSRT(enabled bool) {
	if a.demo {
		a.toastAsync("預覽模式無法啟用 SRT 輸出")
		return
	}
	if a.closed.Load() {
		return
	}
	go func() {
		st, err := a.sidecar.SetSRT(enabled)
		if err != nil {
			a.toastAsync("SRT 輸出設定失敗：" + err.Error())
			return
		}
		switch {
		case st.Error != "":
			a.toastAsync("SRT 輸出啟動失敗：" + st.Error)
		case st.Enabled:
			url := st.URL
			if url == "" {
				url = fmt.Sprintf("srt://<本機 IP>:%d", st.Port)
			}
			a.toastAsync("SRT 輸出已啟用：" + url)
		default:
			a.toastAsync("SRT 輸出已停用")
		}
	}()
}

func (a *mirrpaneApp) buildSettingsAudio(c *ui.Context) {
	settingsCard(c, func() {
		sectionLabel(c, "輸出裝置")
		if a.demo {
			ui.Text(c, "預覽模式不連接接收器，無法列出輸出裝置。").FontSize(12.5).TextColor(colMuted)
			return
		}
		if !a.audioDevicesLoaded && !a.audioDevicesLoading && a.audioDevicesErr == "" {
			a.loadAudioDevices()
		}
		if a.audioDevicesErr != "" {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
				ui.Text(c, "無法取得輸出裝置："+a.audioDevicesErr).FontSize(12.5).TextColor(colWarn).Grow(1)
				if softButton(c, "set-audio-retry", icons.refresh, "重試", false, func() {
					a.audioDevicesErr = ""
					a.loadAudioDevices()
				}) {
				}
			})
			return
		}
		if !a.audioDevicesLoaded {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(9).Children(func() {
				ui.Spinner(c)
				ui.Text(c, "正在列出輸出裝置…").FontSize(12.5).TextColor(colMuted)
			})
			return
		}
		opts := audioDeviceOptions(a.audioDevices, a.audioDeviceChoice, a.audioDeviceDefault)
		choice := audioDeviceLabel(a.audioDeviceChoice, a.audioDeviceDefault)
		settingRow(c, "播放裝置", "切換後立即生效並儲存；裝置拔除時會自動改用系統預設", func(d ui.Element) {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				sel := describe(ui.Select(c.Key("set-audio-dev"), &choice, opts).Width(236).Label("播放裝置").Disabled(a.audioDeviceBusy), d)
				if sel.Changed() {
					a.selectAudioDevice(audioDeviceName(choice, a.audioDeviceDefault))
				}
				if iconButtonQuiet(c, "set-audio-refresh", icons.refresh, "重新整理輸出裝置", a.audioDevicesLoading, false).Clicked() {
					a.loadAudioDevices()
				}
			})
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, "播放")
		vol := a.prefs.Volume
		settingRow(c, "音量", fmt.Sprintf("%.0f%%", vol*100), func(ui.Element) {
			if sliderControl(c, "set-vol", &vol, 0, 1, "音量").Width(236).Changed() {
				next := a.prefs
				next.Volume = vol
				next.Muted = vol <= 0.001
				a.savePrefs(next)
			}
		})
		muted := a.prefs.Muted
		if switchRow(c, "set-mute", "靜音輸出", "保留音量設定，暫時關閉播放（M）", &muted) {
			next := a.prefs
			next.Muted = muted
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "延遲與緩衝")
		bufIdx := indexOf(audioBuffers, a.configDraft.audioBuffer)
		if segmentedField(c, "set-buf", "抗抖動緩衝", "重新啟動後生效",
			&bufIdx, audioBufLabels...) {
			a.configDraft.audioBuffer = audioBuffers[bufIdx]
		}
	})
}

// buildSettingsSystem is the 系統 tab: how the window behaves with the
// notification area, Windows sign-in, and picture rotation, plus the
// picture-only window for OBS Window Capture. Everything here is an instant
// preference, saved as it changes.
func (a *mirrpaneApp) buildSettingsSystem(c *ui.Context) {
	settingsCard(c, func() {
		sectionLabel(c, "視窗與啟動")
		tray := a.prefs.CloseToTray
		if switchRow(c, "set-tray", "關閉視窗時縮到系統匣",
			"接收器與錄影會在背景繼續運作；從系統匣圖示可重新開啟視窗或結束程式", &tray) {
			next := a.prefs
			next.CloseToTray = tray
			a.savePrefs(next)
			a.syncTray()
		}
		startup := a.prefs.LaunchAtStartup
		if switchRow(c, "set-autostart", "開機時自動啟動",
			"登入 Windows 後自動啟動鏡屏（設為縮到系統匣時會直接待在系統匣）", &startup) {
			if a.setLaunchAtStartup(startup) {
				next := a.prefs
				next.LaunchAtStartup = startup
				a.savePrefs(next)
			}
		}
		notify := a.prefs.Notifications
		if switchRow(c, "set-notify", "系統通知",
			"視窗不在前景時，以 Windows 通知顯示連線核准、錄影完成、Android 錯誤與新版本", &notify) {
			next := a.prefs
			next.Notifications = notify
			a.savePrefs(next)
		}
		globals := a.prefs.GlobalShortcuts
		if switchRow(c, "set-global-keys", "全域快捷鍵",
			"在其他視窗使用 Ctrl+Alt+R 錄影、Ctrl+Alt+S 截圖、Ctrl+Alt+M 靜音、Ctrl+Alt+O 切換 Android 熄屏", &globals) {
			next := a.prefs
			next.GlobalShortcuts = globals
			a.savePrefs(next)
			a.syncGlobalShortcuts()
		}
		resize := a.prefs.AutoResizeOnRotate
		if switchRow(c, "set-autoresize", "旋轉時自動調整視窗比例",
			"畫面由直式變橫式（或相反）時，視窗寬高跟著對調，並縮到螢幕範圍內", &resize) {
			next := a.prefs
			next.AutoResizeOnRotate = resize
			a.savePrefs(next)
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "OBS 純畫面視窗")
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			label := "開啟純畫面視窗"
			if a.cleanWindowOpen() {
				label = "關閉純畫面視窗"
			}
			if softButton(c, "sys-clean", icons.display, label, false, a.toggleCleanWindow) {
			}
			ui.Text(c, "無邊框、只有畫面的視窗，可在 OBS 以「視窗擷取」擷取（標題：鏡屏 MirrPane 純畫面）；拖曳移動、Esc 關閉。").
				FontSize(12.5).TextColor(colMuted).Grow(1)
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, "投影模式")
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			label := "開啟投影模式"
			if a.projectorWindowOpen() {
				label = "關閉投影模式"
			}
			if softButton(c, "sys-projector", icons.display, label, false, a.toggleProjectorWindow) {
			}
			detail := "在次要螢幕以無邊框全螢幕顯示鏡像畫面（只有一個螢幕時使用主螢幕）；Esc 關閉。"
			if a.projectorWindowOpen() && a.projectorDisplayName != "" {
				detail = "投影中：" + a.projectorDisplayName + "。Esc 關閉投影視窗。"
			}
			ui.Text(c, detail).FontSize(12.5).TextColor(colMuted).Grow(1)
		})
	})

	settingsCard(c, func() {
		sectionLabel(c, "已信任裝置")
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			label := "顯示已信任裝置"
			if a.showTrusted {
				label = "隱藏已信任裝置"
			}
			if softButton(c, "sys-trusted-toggle", icons.phone, label, false, func() {
				a.showTrusted = !a.showTrusted
				if a.showTrusted {
					a.refreshTrustedSenders()
				}
			}) {
			}
			if a.showTrusted {
				if softButton(c, "sys-trusted-refresh", icons.refresh, "重新整理", false, a.refreshTrustedSenders) {
				}
			}
			ui.Text(c, "可查看已信任的手機名稱與最後連線時間，並只移除其中一台。").
				FontSize(12.5).TextColor(colMuted).Grow(1)
		})
		if a.showTrusted {
			if a.trustedLoading {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Spinner(c)
					ui.Text(c, "正在讀取已信任裝置…").FontSize(12.5).TextColor(colMuted)
				})
			} else if a.trustedErr != "" {
				ui.Text(c, a.trustedErr).FontSize(12.5).TextColor(colWarn)
			} else if len(a.trustedSenders) == 0 {
				ui.Text(c, "目前沒有已信任的裝置。").FontSize(12.5).TextColor(colMuted)
			}
			for i, s := range a.trustedSenders {
				s := s
				ui.Column(c).FillWidth().Padding(10, 12).Radius(radiusControl).Gap(6).
					Background(colWell).Border(1, colHairline).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
						ui.Column(c).Grow(1).Gap(2).Children(func() {
							name := nonEmpty(s.Label, nonEmpty(s.Model, "未命名裝置"))
							ui.Text(c, name).FontSize(13).FontWeight(600).TextColor(colInk).SingleLine()
							meta := shortFingerprint(s.Fingerprint)
							if s.LastSeen != "" {
								meta += " · 最後連線 " + friendlyTrustTime(s.LastSeen)
							}
							ui.Text(c, meta).Font(fontMono).FontSize(12).TextColor(colFaint).SingleLine().Tooltip(s.Fingerprint)
						})
						if a.trustedConfirmFP == s.Fingerprint {
							softButton(c, "trusted-cancel-"+strconv.Itoa(i), nil, "取消", false, func() { a.trustedConfirmFP = "" })
							softButton(c, "trusted-confirm-"+strconv.Itoa(i), icons.close, "確認移除", true, func() { a.revokeTrustedSender(s.Fingerprint) })
						} else {
							if softButton(c, "trusted-revoke-"+strconv.Itoa(i), icons.close, "移除", true, func() { a.trustedConfirmFP = s.Fingerprint }) {
							}
						}
					})
				})
			}
		}
	})

	settingsCard(c, func() {
		sectionLabel(c, "診斷")
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			if softButton(c, "set-diag", icons.logs, "匯出診斷包", false, a.exportDiagnostics) {
			}
			if softButton(c, "set-self-check", icons.check, "系統檢查", false, a.runSelfCheck) {
			}
			ui.Text(c, "將日誌、環境與硬體狀態整理成 ZIP（不含配對金鑰與密碼），方便回報問題；系統檢查會確認 FFmpeg、硬體編碼器、音訊裝置、adb、虛擬攝影機、OBS 外掛、連接埠與網路介面。").
				FontSize(12.5).TextColor(colMuted).Grow(1)
		})
		if a.selfCheckBusy {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Spinner(c)
				ui.Text(c, "正在執行系統檢查…").FontSize(12.5).TextColor(colMuted)
			})
		} else if r := a.selfCheckReport; r != nil {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
				ui.Textf(c, "系統檢查：%d 正常、%d 警告、%d 失敗、%d 略過", r.Summary.OK, r.Summary.Warn, r.Summary.Fail, r.Summary.Skip).
					FontSize(12.5).FontWeight(600).TextColor(colInk)
				ui.Spacer(c)
				if softButton(c, "self-check-copy", icons.copy, "複製完整報告", false, func() {
					var b strings.Builder
					airplayd.FormatSelfCheck(&b, *r)
					c.WriteClipboard(b.String())
					c.Toast("已複製系統檢查報告")
				}) {
				}
			})
			for _, it := range r.Items {
				if it.Status == airplayd.SelfCheckOK {
					continue
				}
				col := colWarn
				label := "警告"
				if it.Status == airplayd.SelfCheckFail {
					col, label = colDanger, "失敗"
				} else if it.Status == airplayd.SelfCheckSkip {
					col, label = colMuted, "略過"
				}
				ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(8).Children(func() {
					ui.Text(c, label).FontSize(12).FontWeight(600).TextColor(col).Width(32).Shrink(0)
					ui.Text(c, it.Name).FontSize(12.5).TextColor(colInk).Shrink(0)
					ui.Text(c, it.Detail).FontSize(12).TextColor(colMuted).Grow(1)
				})
			}
		}
	})
}

// settingsDisclosure renders a compact, keyboard-accessible disclosure row
// (built on ui.CollapsibleBase) with a recessed reference panel below it.
func settingsDisclosure(c *ui.Context, key any, label string, open *bool, build func()) {
	ui.Column(c).FillWidth().Children(func() {
		p := ui.CollapsibleBase(c.Key(key), open)
		tr := p.Trigger.AlignSelf(ui.Start).AlignItems(ui.Center).
			MinHeight(28).Padding(4, 10, 4, 6).Gap(6).
			Radius(radiusControl).Label(label)
		h := progress(tr, "hover", tr.Hovered(), fadeMotion)
		fg := colMuted.Mix(colInk, h)
		tr.Background(colInk.Alpha(colHoverA * h)).TextColor(fg)
		if tr.Pressed() {
			tr.Background(colSurfacePr)
		}
		tr.Children(func() {
			ui.Icon(c, icons.chevron).Width(13).Height(13).
				TextColor(colFaint.Mix(colInk, h)).
				Rotate((p.Progress() - 1) * 90)
			ui.Text(c, label).FontSize(12.5).FontWeight(500).TextColor(fg).SingleLine()
		})
		if panel := p.Panel(func() {
			well(c).FillWidth().Padding(14, 16).Gap(10).Children(build)
		}); panel.Valid() {
			panel.FillWidth().Padding(6, 0, 0, 0)
		}
	})
}

// settingLabelWithHelp renders a setting title with a subtle ⓘ icon carrying
// the full explanation as a tooltip.
func settingLabelWithHelp(c *ui.Context, label, detail string) ui.Element {
	return ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
		ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(colInk).Tooltip(detail)
		ui.Icon(c, icons.help).Width(13).Height(13).TextColor(colFaint).Tooltip(detail)
	})
}

// buildSettingsRecording is the 錄影與 OBS tab: the recording format, quality
// and folder, then the local FLV stream OBS connects to. Everything here is
// an instant preference, saved as it changes.
func (a *mirrpaneApp) buildSettingsRecording(c *ui.Context) {
	ui.Column(c).FillWidth().Gap(12).Children(func() {
		settingsCard(c, func() {
			sectionLabel(c, "錄影")
			formatIdx := indexOf(allowedRecordFormats, a.prefs.RecordFormat)
			const formatDesc = "MP4 通用・MKV 無損音訊"
			const formatDetail = "MP4：通用格式，音訊 AAC；MKV：音訊無損 PCM（Windows 內建播放器不支援，請用 VLC／MPV）"
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
				var descEl ui.Element
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					settingLabelWithHelp(c, "格式", formatDetail)
					descEl = ui.Text(c, formatDesc).FontSize(12.5).TextColor(colMuted).SingleLine().Tooltip(formatDetail)
				})
				if describe(segmentedControl(c, "set-rec-format", &formatIdx, "MP4", "MKV").Label("格式"), descEl).Changed() {
					next := a.prefs
					next.RecordFormat = allowedRecordFormats[formatIdx]
					a.savePrefs(next)
				}
			})
			qualityIdx := indexOf(allowedRecordQualities, a.prefs.RecordQuality)
			const qualityDetail = "僅影響重編碼（AirPlay 中途開始）的 H.264 品質；Android 與串流前直通錄影保留原始位元流"
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
				settingLabelWithHelp(c, "品質", qualityDetail)
				ui.Spacer(c)
				if segmentedControl(c, "set-rec-quality", &qualityIdx, "高", "標準", "精簡").
					Label("品質").Description(qualityDetail).Changed() {
					next := a.prefs
					next.RecordQuality = allowedRecordQualities[qualityIdx]
					a.savePrefs(next)
					a.syncRecordQuality()
				}
			})
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				settingRow(c, "檔名",
					"支援 {date}、{time}、{source} 等參數",
					func(d ui.Element) {
						ui.Column(c).Width(236).Gap(4).Children(func() {
							describe(ui.TextInput(c.Key("set-rec-name"), &a.recordNameDraft).
								Font(fontMono).FontSize(12.5).FillWidth().Label("錄影檔名範本").
								OnChange(func() {
									next := a.prefs
									next.RecordNameTemplate = a.recordNameDraft
									a.savePrefs(next)
								}), d)
							ui.Text(c, "預覽："+a.recordingNamePreview()).FontSize(12).TextColor(colFaint).SingleLine().TruncateMiddle()
						})
					})
				settingsDisclosure(c, "set-rec-name-help", "檔名參數說明", &a.recNameHelpOpen, func() {
					paramRow := func(label, desc string) {
						ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(12).Children(func() {
							ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(colInk).LineHeight(1.5).Width(60).Shrink(0)
							ui.Text(c, desc).FontSize(12).TextColor(colMuted).LineHeight(1.5).Grow(1)
						})
					}
					paramRow("可用參數", "{date}、{time}、{datetime}、{source}、{format}")
					paramRow("自訂格式", "可加格式，如 {date:yyyy-MM-dd}、{time:HH.mm.ss}（yyyy、yy、MM、dd、HH、mm、ss）")
					paramRow("大括號", "{{ 與 }} 代表大括號本身")
				})
			})
			settingRowPath(c, "儲存位置", a.recordingsDirLabel(), func(ui.Element) {
				ui.Row(c).Gap(8).Children(func() {
					if a.prefs.RecordDir != "" {
						if softButton(c, "set-rec-default", nil, "恢復預設", false, func() {
							next := a.prefs
							next.RecordDir = ""
							a.savePrefs(next)
						}) {
						}
					}
					if softButton(c, "set-rec-open", icons.folder, "開啟", false, a.openRecordings) {
					}
					if softButton(c, "set-rec-choose", nil, "變更…", false, a.chooseRecordingsDir) {
					}
				})
			})
			settingsDisclosure(c, "set-rec-advanced", "進階錄影選項（自動錄影・純音訊・重新編碼）", &a.recAdvancedOpen, func() {
				autoRec := a.prefs.AutoRecord
				if switchRow(c, "set-auto-rec", "連線即自動錄影",
					"AirPlay 或 Android 鏡像連線後自動開始錄影；連線結束時自動停止", &autoRec) {
					next := a.prefs
					next.AutoRecord = autoRec
					a.savePrefs(next)
				}
				if a.prefs.AutoRecord {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
						ui.Column(c).Grow(1).Gap(2).Children(func() {
							ui.Text(c, "最長錄影時間").FontSize(13.5).FontWeight(500).TextColor(colInk)
							ui.Text(c, "超過設定時間會自動停止並儲存").FontSize(12.5).TextColor(colMuted)
						})
						idx := indexOfInt(autoRecordMaxChoices, a.prefs.AutoRecordMaxMinutes)
						if segmentedControl(c, "set-auto-rec-max", &idx, "不限制", "15 分", "30 分", "60 分", "120 分").
							Label("最長錄影時間").Changed() {
							next := a.prefs
							next.AutoRecordMaxMinutes = autoRecordMaxChoices[idx]
							a.savePrefs(next)
						}
					})
				}
				audioOnlyRec := a.prefs.RecordAudioOnly
				if switchRow(c, "set-rec-audio-only", "只錄聲音（不錄畫面）",
					"影片工作階段也只輸出純音訊的 MP4／MKV；下次錄影生效", &audioOnlyRec) {
					next := a.prefs
					next.RecordAudioOnly = audioOnlyRec
					a.savePrefs(next)
				}
				forceEncode := a.prefs.RecordForceEncode
				if switchRow(c, "set-rec-force-encode", "一律使用錄影品質重新編碼",
					"連 AirPlay 開頭與 Android 直通也重新編碼，讓品質設定生效（較耗 CPU／GPU）；下次錄影生效", &forceEncode) {
					next := a.prefs
					next.RecordForceEncode = forceEncode
					a.savePrefs(next)
				}
			})
		}).Padding(14, 18).Gap(12)

		settingsCard(c, func() {
			obsURL, obsClients, obsPlugin := "", 0, false
			mirroring := a.snap.Phase == PhaseLive
			if st := a.snap.State; st != nil {
				obsURL = st.ObsURL
				obsClients = st.ObsClients
				obsPlugin = st.ObsPlugin
				mirroring = mirroring || st.Status == "live"
			}
			obsStatus, obsDot, obsTextCol := "OBS 輸出未啟動", colFaint, colMuted
			obsNote := "本機 FLV 串流監聽未啟動，請查看接收器日誌或重啟接收器。"
			switch {
			case a.snap.State == nil && a.snap.Phase == PhaseBooting:
				obsStatus, obsNote = "接收器啟動中…", ""
			case a.snap.State == nil:
				obsStatus, obsNote = "接收器未啟動", "接收器就緒後會顯示 OBS 輸出網址。"
			case obsPlugin && mirroring:
				// The plugin path is the low-latency one; report it over the FLV
				// status when both are connected.
				obsDot, obsTextCol = colOK, colOK
				obsStatus = "OBS 外掛已連線"
			case obsPlugin:
				obsDot, obsTextCol = colWarn, colMuted
				obsStatus = "OBS 外掛已連線・等待鏡像"
			case obsURL == "":
				// Receiver is running but the listener could not start.
			case obsClients > 0 && mirroring:
				obsDot, obsTextCol = colOK, colOK
				if obsClients == 1 {
					obsStatus = "OBS 已連線"
				} else {
					obsStatus = fmt.Sprintf("OBS 已連線（%d）", obsClients)
				}
			case obsClients > 0:
				// OBS connected while nothing is mirrored: the stream is idle.
				obsDot, obsTextCol = colWarn, colMuted
				if obsClients == 1 {
					obsStatus = "OBS 已連線・等待鏡像"
				} else {
					obsStatus = fmt.Sprintf("OBS 已連線（%d）・等待鏡像", obsClients)
				}
			default:
				obsStatus, obsDot, obsTextCol = "等待 OBS 連線", colMuted, colMuted
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionLabel(c, "OBS 輸出")
				ui.Spacer(c)
				statusDot(c, obsDot, 6)
				ui.Text(c, obsStatus).FontSize(12.5).TextColor(obsTextCol).SingleLine()
			})
			if obsURL != "" {
				well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Text(c, obsURL).Font(fontMono).FontSize(13).TextColor(colInk).
						FontFeatures("tnum").Grow(1).SingleLine().TruncateMiddle().Selectable().Tooltip(obsURL)
					softButton(c, "obs-copy-url", icons.copy, "複製網址", false, func() {
						c.WriteClipboard(obsURL)
						c.Toast("已複製 " + obsURL)
					})
				})
			} else if obsNote != "" {
				ui.Text(c, obsNote).FontSize(12.5).TextColor(colMuted)
			}
			pluginStatus, pluginCol, pluginButton := "未安裝", colMuted, "安裝 OBS 外掛"
			switch a.obsPluginStatus() {
			case obsPluginInstalled:
				pluginStatus, pluginCol, pluginButton = "已安裝", colOK, "重新安裝"
			case obsPluginOutdated:
				pluginStatus, pluginCol, pluginButton = "有新版可更新", colWarn, "更新外掛"
			case obsPluginBundledMissing:
				pluginStatus, pluginCol, pluginButton = "此建置未隨附外掛檔", colFaint, ""
			case obsPluginIncompatible:
				pluginStatus, pluginCol, pluginButton = "隨附的外掛檔版本不相容", colWarn, ""
			}
			const pluginHint = "推薦新增「鏡屏 MirrPane（低延遲）」來源；安裝或更新前請先關閉 OBS。"
			well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
					ui.Text(c, "OBS 外掛（低延遲）").FontSize(13).TextColor(colInk).Tooltip(pluginHint)
					ui.Icon(c, icons.help).Width(13).Height(13).TextColor(colFaint).Tooltip(pluginHint)
				})
				statusDot(c, pluginCol, 6)
				ui.Text(c, pluginStatus).FontSize(12.5).TextColor(pluginCol).SingleLine()
				ui.Spacer(c)
				if pluginButton != "" {
					if softButton(c, "obs-plugin-install", nil, pluginButton, false, func() {
						if err := installOBSPlugin(a.obsPluginBundledPath()); err != nil {
							c.Toast("OBS 外掛安裝失敗：" + err.Error())
							return
						}
						a.invalidateOBSPluginStatus()
						c.Toast("已安裝 OBS 外掛，重新啟動 OBS 後在來源新增「鏡屏 MirrPane（低延遲）」")
					}) {
					}
				}
				if st := a.obsPluginStatus(); st == obsPluginInstalled || st == obsPluginOutdated {
					if softButton(c, "obs-plugin-remove", nil, "移除", true, func() {
						if err := removeOBSPlugin(); err != nil {
							c.Toast("移除 OBS 外掛失敗：" + err.Error())
							return
						}
						a.invalidateOBSPluginStatus()
						c.Toast("已移除 OBS 外掛")
					}) {
					}
				}
			})
			const cleanWindowDetail = "無邊框、只有畫面的視窗，可在 OBS 以「視窗擷取」擷取（標題：鏡屏 MirrPane 純畫面）；拖曳移動、Esc 關閉。"
			settingsDisclosure(c, "obs-help", "OBS 設定說明", &a.obsHelpOpen, func() {
				groupIdx := 0
				helpGroup := func(title string, lines ...string) {
					if groupIdx > 0 {
						ui.Box(c).FillWidth().Height(1).Background(colHairline)
					}
					groupIdx++
					ui.Column(c).FillWidth().Gap(6).Children(func() {
						ui.Text(c, title).FontSize(12.5).FontWeight(600).TextColor(colInk).LineHeight(1.4)
						for _, line := range lines {
							ui.Text(c, line).FontSize(12).TextColor(colMuted).LineHeight(1.55)
						}
					})
				}
				helpGroup("外掛模式（低延遲）",
					"在 OBS 新增「鏡屏 MirrPane（低延遲）」來源後，畫面與聲音直接從共享記憶體讀取，不經編碼、網路或 FFmpeg 分析；使用 D3D11VA 解碼且與 OBS 同一張顯卡時走 GPU 零複製，鏡屏視窗同時顯示畫面也維持零複製（同一張解碼畫面另以下載 NV12 直接供應視窗）；只有不同顯卡或軟體解碼時才改用 CPU 複製。",
					"安裝或更新前請先關閉 OBS；免安裝版 OBS 請改把 DLL 放進 obs-plugins\\64bit。",
				)
				helpGroup("媒體來源（FLV）",
					"OBS 新增「媒體來源」→ 取消勾選「本機檔案」→ 在「輸入」貼上網址（請先開始鏡像）。",
					"「網路緩衝」請設為 0（大於 0 會讓 OBS 重播分析時讀到的畫面，固定多出約 1 秒延遲）；「FFmpeg 選項」可填 fpsprobesize=0，把開始播放前的分析從約 40 個畫面縮到幾個。",
					"AirPlay 在 OBS 先連上時直接重送開頭關鍵影格，第一張畫面約 0.05 秒就出現，不用等編碼器；OBS 較晚才連上時改由已在背景預先開啟的高品質編碼器補送關鍵影格。播放器收到第一張關鍵影格後的前 48 張畫面都是關鍵影格（涵蓋 OBS 預設 40 個畫面的分析），之後每 0.25 秒一個（軟體編碼器 0.5 秒），只影響中途加入或中斷後的恢復，不會加在已播放的畫面上。Android 為原始 H.264 直通，在這段期間會持續要求手機補送關鍵影格。",
				)
				helpGroup("純畫面視窗（視窗擷取）",
					cleanWindowDetail,
					"可於「系統」分頁的「OBS 純畫面視窗」開啟。",
				)
			})
		}).Padding(14, 18).Gap(12)

		settingsCard(c, func() {
			vircamInUse := false
			if st := a.snap.State; st != nil {
				vircamInUse = st.VirtualCamera
			}
			vircamStateNow := a.vircamStatus()
			vircamDet := a.vircamDetectCache
			vircamRegisteredNow := vircamDet.registered
			vircamStatus, vircamDot, vircamCol, vircamAction := "未安裝", colMuted, colMuted, "安裝虛擬攝影機"
			switch vircamStateNow {
			case vircamInstalled:
				if vircamDet.machineWide {
					vircamStatus, vircamDot, vircamCol, vircamAction = "已安裝", colOK, colOK, "重新安裝虛擬攝影機"
				} else {
					// Only the per-user registration exists: apps that do not
					// read HKCU\Software\Classes (抖音直播伴侶) cannot see it.
					vircamStatus, vircamDot, vircamCol, vircamAction = "已安裝（僅目前使用者）", colWarn, colWarn, "安裝到全系統"
				}
			case vircamOutdated:
				vircamStatus, vircamDot, vircamCol, vircamAction = "有新版可更新", colWarn, colWarn, "更新虛擬攝影機"
			case vircamBundledMissing:
				vircamStatus, vircamDot, vircamCol, vircamAction = "此建置未隨附虛擬攝影機元件", colFaint, colMuted, ""
			case vircamBundledIncompatible:
				vircamStatus, vircamDot, vircamCol, vircamAction = "隨附的虛擬攝影機元件版本不相容", colWarn, colWarn, ""
			}
			if a.vircamBusy {
				vircamStatus, vircamDot, vircamCol, vircamAction = "處理中…", colMuted, colMuted, ""
			} else if vircamInUse {
				vircamStatus, vircamDot, vircamCol = "使用中", colOK, colOK
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionLabel(c, "虛擬攝影機")
				ui.Spacer(c)
				statusDot(c, vircamDot, 6)
				ui.Text(c, vircamStatus).FontSize(12.5).TextColor(vircamCol).SingleLine()
			})
			const vircamHint = "安裝後（可能需要重新啟動）在抖音直播伴侶等 DirectShow 應用程式的攝影機來源選擇「鏡屏 MirrPane」；只提供畫面，聲音請用應用程式的系統音來源。"
			well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(5).Children(func() {
					ui.Text(c, "虛擬攝影機（其他直播軟體）").FontSize(13).TextColor(colInk).Tooltip(vircamHint)
					ui.Icon(c, icons.help).Width(13).Height(13).TextColor(colFaint).Tooltip(vircamHint)
				})
				ui.Spacer(c)
				// Offer 移除 whenever any registration exists, including a
				// build whose bundled DLL is missing: otherwise the card could
				// not clear a registration left by an older folder.
				if vircamRegisteredNow && !a.vircamBusy {
					if softButton(c, "vircam-remove", nil, "移除", false, func() {
						if msg := a.startVircamRemove(); msg != "" {
							c.Toast(msg)
						}
					}) {
					}
				}
				if vircamAction != "" && !a.vircamBusy {
					if softButton(c, "vircam-install", nil, vircamAction, false, func() {
						a.startVircamInstall()
					}) {
					}
				}
			})
			ui.Text(c, "安裝會先要求系統管理員權限寫入全系統（取消時改為只安裝到目前使用者），之後以系統管理員身分執行的應用程式（如抖音直播伴侶）也能選用；64 位元 DirectShow 應用程式可直接選取。只提供畫面，聲音請在應用程式選擇系統音來源。").
				FontSize(12).TextColor(colFaint).LineHeight(1.5)
		}).Padding(14, 18).Gap(12)

		settingsCard(c, func() {
			var srtURL, srtErr string
			var srtPort, srtClients int
			mirroring := a.snap.Phase == PhaseLive
			if st := a.snap.State; st != nil {
				srtURL, srtPort, srtClients, srtErr = st.SRTURL, st.SRTPort, st.SRTClients, st.SRTError
				mirroring = mirroring || st.Status == "live"
			}
			srtOn := srtPort > 0
			srtStatus, srtDot, srtCol := "SRT 輸出未啟用", colFaint, colMuted
			switch {
			case a.snap.State == nil && a.snap.Phase == PhaseBooting:
				srtStatus = "接收器啟動中…"
			case a.snap.State == nil:
				srtStatus = "接收器未啟動"
			case srtOn && srtClients > 0 && mirroring:
				srtDot, srtCol = colOK, colOK
				if srtClients == 1 {
					srtStatus = "SRT 已連線"
				} else {
					srtStatus = fmt.Sprintf("SRT 已連線（%d）", srtClients)
				}
			case srtOn && srtClients > 0:
				srtDot, srtCol = colWarn, colMuted
				srtStatus = "SRT 已連線・等待鏡像"
			case srtOn:
				srtStatus = "等待 SRT 連線"
			case srtErr != "":
				srtDot, srtCol = colWarn, colWarn
				srtStatus = "SRT 輸出啟動失敗"
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sectionLabel(c, "SRT 輸出")
				ui.Spacer(c)
				statusDot(c, srtDot, 6)
				ui.Text(c, srtStatus).FontSize(12.5).TextColor(srtCol).SingleLine()
			})
			want := srtOn
			srtDesc := "UDP 47822・未加密，請僅在可信任區網開啟"
			srtDetail := "以 MPEG-TS 透過 SRT 監聽（UDP 47822），OBS、VLC 等播放器可用 srt:// 網址連線。監聽所有網路介面且未加密，請只在可信任的區域網路開啟。"
			if a.srtEncrypted {
				srtDesc = "UDP 47822・已加密（SRT AES），需輸入密碼連線"
				srtDetail = "以 MPEG-TS 透過 SRT 監聽（UDP 47822），已設定密碼加密；播放器連線時需提供相同密碼（passphrase）。"
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(16).Children(func() {
				var descEl ui.Element
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					settingLabelWithHelp(c, "啟用 SRT 輸出（實驗性）", srtDetail)
					descEl = ui.Text(c, srtDesc).FontSize(12.5).TextColor(colMuted).SingleLine().Tooltip(srtDetail)
				})
				if describe(switchControl(c, "set-srt", "啟用 SRT 輸出（實驗性）", &want), descEl).Changed() {
					a.setSRT(want)
				}
			})
			if srtURL != "" {
				well(c).Row().FillWidth().MinHeight(40).Padding(4, 6, 4, 10).AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Text(c, srtURL).Font(fontMono).FontSize(13).TextColor(colInk).
						FontFeatures("tnum").Grow(1).SingleLine().TruncateMiddle().Selectable().Tooltip(srtURL)
					softButton(c, "srt-copy-url", icons.copy, "複製網址", false, func() {
						c.WriteClipboard(srtURL)
						c.Toast("已複製 " + srtURL)
					})
				})
			} else if srtErr != "" {
				ui.Text(c, "SRT 輸出錯誤："+srtErr).FontSize(12.5).TextColor(colWarn)
			}
			if a.demo {
				ui.Text(c, "預覽模式不連接接收器，無法啟用 SRT 輸出。").FontSize(12).TextColor(colFaint)
			} else {
				settingsDisclosure(c, "set-srt-options", "SRT 進階選項（加密・連線數・介面）", &a.srtOptionsOpen, func() {
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, "SRT 密碼（10–80 位元組；留空表示不變）").FontSize(12.5).TextColor(colInk)
						ui.TextInput(c.Key("srt-pass"), &a.srtPassDraft).Password().
							FillWidth().Font(fontMono).FontSize(12.5).
							Placeholder("留空保留目前密碼；按「清除密碼」停用加密").
							Label("SRT 密碼")
					})
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, "最多連線數").FontSize(12.5).TextColor(colInk)
						idx := indexOfInt(srtClientChoices, a.srtMaxChoice)
						if segmentedControl(c, "srt-max-clients", &idx, "無限制", "4", "8", "16").Label("SRT 最多連線數").Changed() {
							a.srtMaxChoice = srtClientChoices[idx]
						}
					})
					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Text(c, "綁定介面 IP（留空表示所有介面）").FontSize(12.5).TextColor(colInk)
						ui.TextInput(c.Key("srt-bind"), &a.srtBindDraft).Font(fontMono).FontSize(12.5).
							FillWidth().Placeholder("例如 192.168.1.10").Label("SRT 綁定介面 IP")
					})
					ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
						if primaryActionButton(c, "srt-apply-options", icons.check, "套用 SRT 選項", a.srtOptionBusy) {
							a.applySRTOptions(false)
						}
						if a.srtEncrypted {
							if softButton(c, "srt-clear-pass", icons.close, "清除密碼（停用加密）", true, func() {
								a.applySRTOptions(true)
							}) {
							}
						}
						ui.Text(c, "變更後會重新啟動 SRT 監聽；密碼以 DPAPI 保護存放，不會顯示在日誌或狀態中。").
							FontSize(12).TextColor(colMuted).Grow(1)
					})
				})
			}
		}).Padding(14, 18).Gap(12)
	})
}

// infoRow lays out one read-only telemetry line.
func infoRow(c *ui.Context, label, value string) {
	ui.Row(c).FillWidth().Children(func() {
		ui.Text(c, label).FontSize(12.5).TextColor(colMuted)
		ui.Spacer(c)
		ui.Text(c, value).Font(fontMono).FontSize(12.5).TextColor(colInk).FontFeatures("tnum")
	})
}

// buildShortcutsModal shows an in-app keyboard shortcut reference sheet.
func (a *mirrpaneApp) buildShortcutsModal(c *ui.Context) {
	a.modalOverlay(c.Key("shortcuts-panel"), "快捷鍵一覽", &a.showShortcuts, 520, 0, 20, 14, false, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Icon(c, icons.help).Width(17).Height(17).TextColor(colAccentText)
			ui.Text(c, "快捷鍵一覽").Font(fontDisplay).FontSize(16.5).Bold().TextColor(colInk)
			ui.Spacer(c)
			if iconButtonQuiet(c, "help-close", icons.close, "關閉 (Esc)", false, false).Clicked() {
				a.showShortcuts = false
			}
		})
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				sectionLabel(c, "全域與視窗")
				infoRow(c, "全螢幕／雙擊畫面（非 Android）", "F11")
				infoRow(c, "視窗置頂", "Ctrl+T")
				infoRow(c, "開啟設定", "Ctrl+K / Ctrl+,")
				infoRow(c, "開啟日誌", "Ctrl+L")
				infoRow(c, "快捷鍵一覽", "F1 / ?")
				infoRow(c, "關閉對話框／離開全螢幕", "Esc")

				ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(2)
				sectionLabel(c, "鏡像畫面與聲音")
				infoRow(c, "叫出並聚焦串流工具列", "F10")
				infoRow(c, "隱藏／顯示工具列（移到視窗頂端或按 B 可叫回）", "B")
				infoRow(c, "儲存截圖", "Ctrl+S")
				infoRow(c, "開始／停止錄影", "Ctrl+R")
				infoRow(c, "中斷連線", "Ctrl+D")
				infoRow(c, "順時針旋轉 90°", "R")
				infoRow(c, "水平翻轉", "H")
				infoRow(c, "切換填滿視窗", "Z")
				infoRow(c, "切換靜音", "M")
				infoRow(c, "切換效能 HUD", "I")

				ui.Box(c).FillWidth().Height(1).Background(colHairline).MarginY(2)
				sectionLabel(c, "Android 鏡像控制")
				infoRow(c, "返回鍵", "Esc")
				infoRow(c, "熄屏操控（Android）", "Ctrl+O")
				infoRow(c, "輸入文字到 Android（彈出輸入框）", "F2")
				infoRow(c, "貼上電腦剪貼簿文字到 Android", "Ctrl+Shift+V")
				infoRow(c, "裝置導覽按鍵（工具列未聚焦時）", "方向鍵 / Enter / Tab / Backspace / Delete")
			})
		})
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			primaryButton(c, "help-done", icons.check, "關閉", func() { a.showShortcuts = false })
		})
	})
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

func (a *mirrpaneApp) toastAsync(msg string) {
	if a.closed.Load() {
		return
	}
	a.dispatchUI(func() { a.pendingToast = msg })
}

// updateCheckDelay lets startup settle before the first background check, and
// updateCheckInterval is the gap between checks after a successful one.
const (
	updateCheckDelay    = 5 * time.Second
	updateCheckInterval = 12 * time.Hour
)

// updateRetryBackoff is how long a failed background check waits before
// trying again: a network that is not up yet at logon (Wi-Fi, DNS, a proxy)
// must not suppress update checks for the whole session. After the last step
// the loop falls back to updateCheckInterval.
var updateRetryBackoff = [...]time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// updateHTTPClient fetches the releases API with a bounded timeout; the
// default transport keeps the environment's proxy settings.
var updateHTTPClient = &http.Client{Timeout: 10 * time.Second}

// startUpdateChecks polls the newest published release in the background:
// shortly after startup, then every updateCheckInterval, retrying sooner
// after a failure. Development builds never auto-check (no release version to
// compare), and demo mode has no network traffic.
func (a *mirrpaneApp) startUpdateChecks() {
	if a.demo || appVersion == "dev" {
		return
	}
	go func() {
		timer := time.NewTimer(updateCheckDelay)
		defer timer.Stop()
		<-timer.C
		failures := 0
		for !a.closed.Load() {
			err := <-a.runUpdateCheck(false)
			wait := updateCheckInterval
			if err != nil {
				if failures >= len(updateRetryBackoff) {
					failures = len(updateRetryBackoff) - 1
				}
				wait = updateRetryBackoff[failures]
				failures++
			} else {
				failures = 0
			}
			time.Sleep(wait)
		}
	}()
}

// checkUpdatesNow starts a manual check unless one is already running. The
// result clears updateChecking through the same dispatchUI path that applies
// the result.
func (a *mirrpaneApp) checkUpdatesNow() {
	if a.updateChecking {
		return
	}
	a.updateChecking = true
	a.runUpdateCheck(true)
}

// runUpdateCheck fetches the latest release and applies the result on the UI
// thread. A manual run (the settings button) ignores the check toggle; the
// skipped version only hides the announcement, it never blocks the fetch.
// When checks overlap, only the most recently started one applies its result.
// The returned channel receives the fetch error once the check finished (nil
// on success, or when automatic checks are off and nothing was fetched).
func (a *mirrpaneApp) runUpdateCheck(manual bool) <-chan error {
	done := make(chan error, 1)
	if a.closed.Load() || a.demo {
		done <- nil
		return done
	}
	seq := a.updateSeq.Add(1)
	beta := a.prefs.BetaUpdates
	go func() {
		if !manual && !a.updateCheckOn.Load() {
			done <- nil
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var (
			rel updatecheck.Release
			err error
		)
		if beta {
			var list []updatecheck.Release
			list, err = updatecheck.FetchList(ctx, updateHTTPClient, updatecheck.ListURL, "MirrPane/"+appVersion)
			if err == nil {
				if picked, ok := updatecheck.PickLatest(list, appVersion, true); ok {
					rel = picked
				} else {
					rel = updatecheck.Release{TagName: "v" + strings.TrimPrefix(appVersion, "v")}
				}
			}
		} else {
			rel, err = updatecheck.Fetch(ctx, updateHTTPClient, updatecheck.LatestURL, "MirrPane/"+appVersion)
		}
		a.dispatchUI(func() {
			if a.closed.Load() || a.updateSeq.Load() != seq {
				return
			}
			a.updateChecking = false
			a.updateCheckedAt = time.Now()
			a.updateErr = err != nil
			if err != nil {
				// Keep the last known release: a failed refresh only means
				// the app could not confirm it, not that it is gone.
				if manual {
					a.pendingToast = "檢查更新失敗：" + updateErrorText(err)
				}
				return
			}
			if rel.Draft || (rel.Prerelease && !beta) {
				// releases/latest never serves these; ignore if it ever does.
				return
			}
			latest := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v"), "V")
			a.updateLatest = latest
			a.updateAssets = rel.Assets
			a.updateBody = rel.Body
			if u, perr := url.Parse(rel.HTMLURL); perr == nil && u.Scheme == "https" && strings.EqualFold(u.Host, "github.com") {
				a.updateURL = rel.HTMLURL
			} else {
				a.updateURL = ""
			}
			if manual {
				if cmp, ok := updatecheck.Compare(appVersion, latest); ok && cmp >= 0 {
					a.pendingToast = "已是最新版本（v" + strings.TrimPrefix(appVersion, "v") + "）"
				}
			} else if updateAvailable(appVersion, latest, a.prefs.SkippedUpdate) && a.notifiedUpdate != latest {
				a.notifiedUpdate = latest
				a.notifyDesktop("mirrpane-update", "有新版本 v"+latest,
					"開啟鏡屏設定即可查看版本資訊與下載連結。", func() {
						a.showMainWindow()
						a.openSettings()
					})
			}
		})
		done <- err
	}()
	return done
}

// updateErrorText translates the update check's network errors for the
// Chinese UI; unexpected errors keep their original text.
func updateErrorText(err error) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() || errors.Is(urlErr.Err, context.DeadlineExceeded) {
			return "連線逾時，請檢查網路後再試"
		}
		return "無法連線到 GitHub，請檢查網路後再試"
	}
	const httpPrefix = "releases API answered HTTP "
	if msg := err.Error(); strings.HasPrefix(msg, httpPrefix) {
		return "GitHub 回應 HTTP " + strings.TrimPrefix(msg, httpPrefix) + "，請稍後再試"
	}
	return err.Error()
}

// updateAvailable reports whether latest is a newer release than current and
// not the version the user chose to skip.
func updateAvailable(current, latest, skipped string) bool {
	if latest == "" {
		return false
	}
	skip := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(skipped), "v"), "V")
	if skip == latest {
		return false
	}
	cmp, ok := updatecheck.Compare(current, latest)
	return ok && cmp < 0
}

// releaseNotesExcerpt condenses a GitHub release body to a few readable lines
// for the settings update row.
func releaseNotesExcerpt(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	lines := strings.Split(body, "\n")
	out := make([]string, 0, 3)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "**Full Changelog**") {
			continue
		}
		out = append(out, line)
		if len(out) == 3 {
			break
		}
	}
	text := strings.Join(out, " · ")
	runes := []rune(text)
	if len(runes) > 180 {
		text = string(runes[:180]) + "…"
	}
	return text
}

// updateOffer returns the newer version the settings tab should announce, or "".
func (a *mirrpaneApp) updateOffer() string {
	if updateAvailable(appVersion, a.updateLatest, a.prefs.SkippedUpdate) {
		return a.updateLatest
	}
	return ""
}

// updateStatusText names the state of the check for the settings tab.
func (a *mirrpaneApp) updateStatusText() string {
	if appVersion == "dev" {
		return "開發版本，不檢查更新"
	}
	if a.updateCheckedAt.IsZero() {
		return "尚未檢查更新"
	}
	if a.updateErr {
		if !a.updateCheckOn.Load() {
			return "上次檢查失敗（自動檢查已關閉）"
		}
		return "上次檢查失敗，稍後會再試"
	}
	if a.updateLatest == "" {
		return "已是最新版本"
	}
	cmp, ok := updatecheck.Compare(appVersion, a.updateLatest)
	switch {
	case !ok:
		return "版本標籤無法辨識（v" + a.updateLatest + "）"
	case cmp >= 0:
		return "已是最新版本"
	default:
		return "已略過 v" + a.updateLatest
	}
}

func (a *mirrpaneApp) openUpdatePage() {
	if a.updateURL == "" {
		a.pendingToast = "找不到版本頁面，請開啟 GitHub Releases"
		return
	}
	if err := openURL(a.updateURL); err != nil {
		a.pendingToast = "無法開啟瀏覽器：" + err.Error()
	}
}

func pinLabel(pinned bool) string {
	if pinned {
		return "取消置頂"
	}
	return "視窗置頂"
}

func fullscreenLabel(fs bool) string {
	if fs {
		return "離開全螢幕"
	}
	return "全螢幕"
}

func flipLabel(on bool) string {
	if on {
		return "翻轉：開"
	}
	return "翻轉：關"
}

func fillLabel(on bool) string {
	if on {
		return "填滿：開"
	}
	return "填滿：關"
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// reasonText renders a receiver state reason for the Traditional Chinese UI.
// The receiver's internal tokens are compared in code too (for example
// "audio"), so they are translated here instead of on the receiver side; any
// other non-empty text, such as the Android manager's own Chinese progress
// message, is shown as sent.
func reasonText(reason, fallback string) string {
	if strings.TrimSpace(reason) == "" {
		return fallback
	}
	switch reason {
	case "fairplay setup":
		return "正在進行 FairPlay 驗證…"
	case "pair-setup":
		return "正在進行裝置配對…"
	case "sender closed the stream":
		return "傳送端已中斷串流"
	}
	return reason
}

func shortFingerprint(fp string) string {
	if len(fp) <= 16 {
		return fp
	}
	return fp[:8] + "…" + fp[len(fp)-8:]
}

// openFolder opens dir in the system file manager. Tests replace it so they
// never launch Explorer.
var openFolder = func(dir string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer.exe", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// openURL opens an https link in the user's browser. Only GitHub links are
// expected (the release page the checker stored); anything else is refused so
// a tampered response cannot launch arbitrary schemes.
func openURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") {
		return fmt.Errorf("refusing to open %q", raw)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", raw)
	case "darwin":
		cmd = exec.Command("open", raw)
	default:
		cmd = exec.Command("xdg-open", raw)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
