package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUIPrefsDefaultsClampsAndPersistence(t *testing.T) {
	dir := t.TempDir()

	// Missing file returns defaults.
	got := LoadUIPrefs(dir)
	def := DefaultUIPrefs()
	if got != def {
		t.Fatalf("LoadUIPrefs(missing) = %+v, want %+v", got, def)
	}

	// Older preference files can contain out-of-range values or unknown enum names.
	raw := `{
  "filterQuality": "ultra",
  "brightness": 0.9,
  "contrast": 0.1,
  "saturation": 3.0,
  "flipHorizontal": true,
  "fillViewport": true,
  "showHud": true,
  "hudCorner": "middle",
  "barHideSeconds": 7,
  "muted": true,
  "volume": -0.5
}`
	path := UIPrefsPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	clamped := LoadUIPrefs(dir)
	if clamped.FilterQuality != "medium" ||
		clamped.Brightness != 0.3 ||
		clamped.Contrast != 0.7 ||
		clamped.Saturation != 1.5 ||
		!clamped.FlipHorizontal ||
		!clamped.FillViewport ||
		!clamped.ShowHud ||
		clamped.HudCorner != "bottomLeft" ||
		clamped.BarHideSeconds != 2 ||
		!clamped.Muted ||
		clamped.Volume != 0.0 {
		t.Fatalf("unexpected clamped prefs: %+v", clamped)
	}

	clamped.HudCorner = "topRight"
	clamped.BarHideSeconds = 4
	clamped.Volume = 0.4567
	if err := clamped.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded := LoadUIPrefs(dir)
	if reloaded.HudCorner != "topRight" || reloaded.BarHideSeconds != 4 || reloaded.Volume != 0.457 {
		t.Fatalf("reloaded = %+v", reloaded)
	}
}

func TestConfigPatchAndResetIdentity(t *testing.T) {
	dir := t.TempDir()
	if err := SaveConfigPatch(dir, map[string]any{"name": "客廳", "maxFps": 60}); err != nil {
		t.Fatalf("SaveConfigPatch initial: %v", err)
	}
	if err := SaveReceiverName(dir, "  書房  "); err != nil {
		t.Fatalf("SaveReceiverName: %v", err)
	}

	data, err := os.ReadFile(ConfigPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m["name"] != "書房" {
		t.Fatalf("name = %v, want 書房", m["name"])
	}
	if m["maxFps"] != float64(60) {
		t.Fatalf("maxFps = %v, want 60", m["maxFps"])
	}

	if err := ResetIdentity(dir); err != nil {
		t.Fatalf("ResetIdentity: %v", err)
	}
	if _, err := os.Stat(ConfigPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("expected config.json removed, err=%v", err)
	}
}

func TestSidecarStdoutParsingAndAPIHelpers(t *testing.T) {
	var mu sync.Mutex
	var snaps []Snapshot
	s := NewSidecar(t.TempDir(), func(sn Snapshot) {
		mu.Lock()
		snaps = append(snaps, sn)
		mu.Unlock()
	})

	s.handleStdoutLine(`not json`)
	s.handleStdoutLine(`{"event":"ffmpeg_setup","message":"下載中","done":false,"failed":false}`)
	s.handleStdoutLine(`{"event":"ffmpeg_setup","message":"初始化完成","done":true,"failed":false}`)

	mu.Lock()
	if len(snaps) != 2 || snaps[0].Phase != PhaseBooting || snaps[1].Message != "初始化完成" {
		t.Fatalf("unexpected startup snapshots: %+v", snaps)
	}
	mu.Unlock()

	// Spin up mock sidecar HTTP server.
	var lastAction string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/state":
			_, _ = w.Write([]byte(`{"status":"idle","name":"測試機","ip":"192.168.1.10","port":7000,"targetWidth":1920,"targetHeight":1080,"maxFps":60,"decoderMode":"auto","version":"220.68"}`))
		case "/api/disconnect":
			lastAction = "disconnect"
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/audio":
			lastAction = "audio"
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/snapshot":
			lastAction = "snapshot"
			_, _ = w.Write([]byte(`{"path":"C:\\shots\\MirrPane-1.png"}`))
		case "/api/pairing/trust/approve":
			lastAction = "approve"
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/pairing/trust/reject":
			lastAction = "reject"
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/pairing/trust/reset":
			lastAction = "reset"
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s.mu.Lock()
	s.baseURL = srv.URL
	s.mu.Unlock()

	s.tick(t.Context())
	mu.Lock()
	last := snaps[len(snaps)-1]
	mu.Unlock()
	if last.Phase != PhaseWaiting || last.State == nil || last.State.Name != "測試機" {
		t.Fatalf("unexpected polled snapshot: %+v", last)
	}

	muted := true
	vol := 0.5
	if err := s.SetAudio(&muted, &vol); err != nil || lastAction != "audio" {
		t.Fatalf("SetAudio err=%v action=%s", err, lastAction)
	}
	if path, err := s.TakeSnapshot(); err != nil || !strings.HasSuffix(path, "MirrPane-1.png") || lastAction != "snapshot" {
		t.Fatalf("TakeSnapshot path=%q err=%v", path, err)
	}
	if err := s.ApproveSender("abc"); err != nil || lastAction != "approve" {
		t.Fatalf("ApproveSender err=%v", err)
	}
	if err := s.RejectSender("abc"); err != nil || lastAction != "reject" {
		t.Fatalf("RejectSender err=%v", err)
	}
	if err := s.ResetTrustedSenders(); err != nil || lastAction != "reset" {
		t.Fatalf("ResetTrustedSenders err=%v", err)
	}
	if err := s.Disconnect(); err != nil || lastAction != "disconnect" {
		t.Fatalf("Disconnect err=%v", err)
	}
}

func TestSyntheticFrameSourceAndLogTail(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "airplayd.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("l1\r\nl2\r\nl3\r\nl4\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewSidecar(dir, nil)
	tail := s.LogTail(2)
	if len(tail) != 2 || tail[0] != "l3" || tail[1] != "l4" {
		t.Fatalf("LogTail = %v", tail)
	}

	src := NewSyntheticFrameSource(64, 32)
	img1, ok := src.Latest()
	if !ok || img1 == nil || img1.Bounds().Dx() != 64 || img1.Bounds().Dy() != 32 {
		t.Fatalf("first Latest failed: ok=%v img=%v", ok, img1)
	}
	time.Sleep(18 * time.Millisecond)
	img2, ok := src.Latest()
	if !ok || img2 == nil || img1 == img2 {
		t.Fatalf("expected double-buffered second frame, ok=%v same=%v", ok, img1 == img2)
	}
}

func TestSnapshotDiffSkipsUnchangedUIState(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), nil, false)
	defer a.shutdown()

	base := defaultReceiverState()
	base.Status = "idle"
	base.Name = "鏡屏"
	base.IP = "192.168.1.42"
	base.Port = 7000
	base.UptimeSeconds = 1.0

	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseWaiting, State: &base}) {
		t.Fatal("first snapshot must be accepted")
	}

	// Inherently ticking fields that the UI does not display must be skipped.
	ticked := base
	ticked.UptimeSeconds = 9.4
	ticked.VideoFrames = 123
	ticked.AudioFrames = 456
	ticked.Pictures = 120
	ticked.ConsumerAgeMs = 42.5
	ticked.ConsumerAdopted = 99
	ticked.DownloadAvgMs = 0.8
	ticked.ConvertAvgMs = 0.4
	ticked.PublishAvgMs = 0.2
	ticked.AudioHighWater = 60
	ticked.AudioTrims = 2
	ticked.AudioLateDrop = 3
	ticked.Muted = true
	ticked.Volume = 0.25
	if a.acceptSidecarSnapshot(Snapshot{Phase: PhaseWaiting, State: &ticked}) {
		t.Fatal("unchanged UI state with ticking counters should be skipped")
	}

	// Visible waiting-screen change must be accepted.
	ipChanged := ticked
	ipChanged.IP = "192.168.1.99"
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseWaiting, State: &ipChanged}) {
		t.Fatal("IP change must trigger UI update")
	}

	// PendingSender approval card ticks AgeSeconds once per second and must update.
	withPending := ipChanged
	withPending.PendingSender = &PendingSender{Fingerprint: "fp1", Remote: "192.168.1.50", AgeSeconds: 1}
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseConnecting, State: &withPending}) {
		t.Fatal("pending sender must trigger UI update")
	}
	withPending2 := withPending
	withPending2.PendingSender = &PendingSender{Fingerprint: "fp1", Remote: "192.168.1.50", AgeSeconds: 2}
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseConnecting, State: &withPending2}) {
		t.Fatal("pending sender AgeSeconds tick must trigger UI update")
	}

	// Live phase with HUD hidden: sub-integer FPS jitter and HUD-only metrics are skipped.
	live := ipChanged
	live.Status = "live"
	live.Sender = "iPhone"
	live.Width, live.Height = 1920, 1080
	live.FPS = 60.02
	live.DecodeAvgMs = 2.1
	live.AudioOccupancy = 40
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &live}) {
		t.Fatal("transition to live must trigger UI update")
	}
	liveJitter := live
	liveJitter.FPS = 59.98
	liveJitter.DecodeAvgMs = 3.4
	liveJitter.AudioOccupancy = 55
	liveJitter.LagFrames = 2
	liveJitter.Dropped = 1
	if a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &liveJitter}) {
		t.Fatal("hidden HUD telemetry and sub-fps jitter should be skipped when HUD is off")
	}

	// When HUD is visible, HUD metrics must trigger updates while hidden counters still skip.
	a.hudVisible.Store(true)
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &liveJitter}) {
		t.Fatal("HUD telemetry change must trigger UI update when HUD is visible")
	}
	liveCountersOnly := liveJitter
	liveCountersOnly.UptimeSeconds = 55.5
	liveCountersOnly.Pictures = 9999
	liveCountersOnly.ConsumerAgeMs = 1.5
	if a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &liveCountersOnly}) {
		t.Fatal("non-HUD counters must still be skipped when HUD is visible")
	}

	// A raw value crossing a meter threshold inside one rounding bucket must
	// still update: the HUD meter colour is read from the raw value, while the
	// text rounds (app.go meterBand). 139.7 -> 140.3 ms rounds to the same
	// whole millisecond but turns the audio meter from normal to warning.
	belowWarning := liveCountersOnly
	belowWarning.AudioOccupancy = 139.7
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &belowWarning}) {
		t.Fatal("first snapshot below the warning line must be accepted")
	}
	aboveWarning := belowWarning
	aboveWarning.AudioOccupancy = 140.3
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &aboveWarning}) {
		t.Fatal("crossing a meter warning threshold inside one rounding bucket must trigger a UI update")
	}
	inBand := aboveWarning
	inBand.AudioOccupancy = 140.4
	inBand.DecodeP95Ms = aboveWarning.DecodeP95Ms
	if a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &inBand}) {
		t.Fatal("same meter band and same rounded value should still skip")
	}
	belowCritical := inBand
	belowCritical.AudioOccupancy = 179.6
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &belowCritical}) {
		t.Fatal("second threshold crossing from the same bucket must be accepted")
	}
	atCritical := belowCritical
	atCritical.AudioOccupancy = 180.4
	if !a.acceptSidecarSnapshot(Snapshot{Phase: PhaseLive, State: &atCritical}) {
		t.Fatal("crossing the critical threshold inside one rounding bucket must trigger a UI update")
	}
}

func TestEarlySidecarSnapshotsBufferedUntilAttach(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), nil, false)
	defer a.shutdown()

	// Sidecar starts before attachWindow; early snapshots must be retained so
	// fast boot transitions or terminal failures are never dropped.
	a.onSidecarSnapshot(Snapshot{Phase: PhaseBooting, Message: "正在偵測 FFmpeg…"})
	a.onSidecarSnapshot(Snapshot{Phase: PhaseWaiting, State: &ReceiverState{Status: "idle", Name: "鏡屏", IP: "192.168.1.42", Port: 7000}})

	snap, ok := a.attachPendingWindow(nil)
	if !ok {
		t.Fatal("expected buffered early snapshot on attach")
	}
	if snap.Phase != PhaseWaiting || snap.State == nil || snap.State.IP != "192.168.1.42" {
		t.Fatalf("unexpected buffered snapshot: %+v", snap)
	}
	if _, ok := a.attachPendingWindow(nil); ok {
		t.Fatal("pending snapshot should be cleared after drain")
	}
	// Duplicate of the drained snapshot should be skipped.
	if a.acceptSidecarSnapshot(Snapshot{Phase: PhaseWaiting, State: &ReceiverState{Status: "idle", Name: "鏡屏", IP: "192.168.1.42", Port: 7000, UptimeSeconds: 5}}) {
		t.Fatal("duplicate after draining buffered snapshot should be skipped")
	}
}

// AndroidConnect must carry the keep-awake choice on the wire, and
// AndroidDisplayPower must carry the target panel state: these JSON keys are
// the app's only contract with the receiver's Android options.
func TestSidecarAndroidOptionsWireContract(t *testing.T) {
	type call struct{ path, body string }
	var mu sync.Mutex
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, call{r.URL.Path, string(body)})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	s := &Sidecar{}
	s.mu.Lock()
	s.baseURL = srv.URL
	s.mu.Unlock()

	if err := s.AndroidConnect("R58M12345", 0, 0, 0, true, false); err != nil {
		t.Fatalf("AndroidConnect: %v", err)
	}
	if err := s.AndroidDisplayPower(false); err != nil {
		t.Fatalf("AndroidDisplayPower: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	bodies := map[string]map[string]any{}
	for _, c := range calls {
		var m map[string]any
		if err := json.Unmarshal([]byte(c.body), &m); err != nil {
			t.Fatalf("body of %s is not JSON: %v", c.path, err)
		}
		bodies[c.path] = m
	}
	conn := bodies["/api/android/connect"]
	if conn == nil || conn["keepActive"] != true || conn["serial"] != "R58M12345" || conn["clipboardSync"] != false {
		t.Fatalf("AndroidConnect body = %v, want serial, keepActive:true and clipboardSync:false", conn)
	}
	disp := bodies["/api/android/display"]
	if disp == nil || disp["on"] != false {
		t.Fatalf("AndroidDisplayPower body = %v, want on:false", disp)
	}
}
