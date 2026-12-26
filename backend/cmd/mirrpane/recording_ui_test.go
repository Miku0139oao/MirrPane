package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/egoist/mygo/ui"
)

// recordSnap returns a live snapshot carrying rec as the receiver's recording
// state, leaving the rest of base untouched.
func recordSnap(base ReceiverState, rec *RecordingState) Snapshot {
	st := base
	st.Recording = rec
	return Snapshot{Phase: PhaseLive, State: &st}
}

func recordTestBase() ReceiverState {
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1080, 2400
	st.FPS = 60
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: true}
	return st
}

// recordingToggleTestApp returns a non-demo app showing a live Android session
// whose sidecar talks to the fake receiver on handler. There is no receiver
// process here; the audio-sync preference hand-off is skipped so the
// background pref writer never talks to the fake receiver.
func recordingToggleTestApp(t *testing.T, handler fakeHandler) *mirrpaneApp {
	t.Helper()
	client := newFakeReceiver(t, handler)
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	st := defaultReceiverState()
	st.Status = "live"
	st.Source = "android"
	st.Sender = "Pixel 9"
	st.Width, st.Height = 1080, 2400
	st.Android = &AndroidState{Phase: "live", Serial: "emulator-5554", Device: "Pixel 9",
		Width: 1080, Height: 2400, Audio: true}
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st})
	useFakeReceiver(a.sidecar, client)
	return a
}

// The elapsed clock inside a recording rebuilds the window once per second,
// not on every 350ms poll, while every other field still counts as a change.
func TestEqualRecordingStateSecondGranularity(t *testing.T) {
	if !equalRecordingState(nil, nil) {
		t.Fatal("two absent recording states compared unequal")
	}
	rec := &RecordingState{Active: true, Path: "rec.mkv", Bytes: 100, ElapsedMs: 1234, Seq: 2}
	if equalRecordingState(nil, rec) || equalRecordingState(rec, nil) {
		t.Fatal("a present recording state compared equal to an absent one")
	}
	same := *rec
	same.ElapsedMs = 1999
	if !equalRecordingState(rec, &same) {
		t.Fatal("the elapsed clock within one visible second rebuilt the window")
	}
	next := *rec
	next.ElapsedMs = 2000
	if equalRecordingState(rec, &next) {
		t.Fatal("the elapsed clock crossing a second did not rebuild the window")
	}
	for name, mutate := range map[string]func(*RecordingState){
		"active":     func(r *RecordingState) { r.Active = false },
		"converting": func(r *RecordingState) { r.Converting = true },
		"path":       func(r *RecordingState) { r.Path = "other.mkv" },
		"bytes":      func(r *RecordingState) { r.Bytes = 101 },
		"note":       func(r *RecordingState) { r.Note = "沒有收到可錄製的內容" },
		"seq":        func(r *RecordingState) { r.Seq = 3 },
	} {
		changed := *rec
		mutate(&changed)
		if equalRecordingState(rec, &changed) {
			t.Fatalf("a changed %s field was ignored by the rebuild check", name)
		}
	}
}

func TestSnapshotUIChangedTracksRecording(t *testing.T) {
	base := recordSnap(recordTestBase(), &RecordingState{Active: true, Path: "rec.mkv", Bytes: 100, ElapsedMs: 1234})
	same := recordSnap(recordTestBase(), &RecordingState{Active: true, Path: "rec.mkv", Bytes: 100, ElapsedMs: 1900})
	if snapshotUIChanged(base, same, false) {
		t.Fatal("a poll with the same visible recording second rebuilt the window")
	}
	ended := recordSnap(recordTestBase(), &RecordingState{Path: "rec.mkv", Bytes: 4096, ElapsedMs: 5000, Seq: 1})
	if !snapshotUIChanged(base, ended, false) {
		t.Fatal("a finished recording did not count as a UI change")
	}
}

// A running recording shows a REC pill with the elapsed clock over the
// picture and flips the toolbar button to stop; the pill stays after the
// toolbar auto-hides so a recording is never silent on screen.
func TestRecordBadgeAndToolbarButton(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	base := recordTestBase()
	if a.pendingToast != "" {
		t.Fatalf("unexpected initial toast %q", a.pendingToast)
	}
	a.applySnapshot(recordSnap(base, &RecordingState{}))
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); !ok {
		t.Fatalf("idle live toolbar lost its record button: %v", view.Texts())
	}
	if view.HasText("REC 0:00") {
		t.Fatalf("an idle session painted a REC badge: %v", view.Texts())
	}

	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261221-120000.mkv")
	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: recPath, ElapsedMs: 12345, Bytes: 2048}))
	view.Frame()
	if !view.HasText("REC 0:12") {
		t.Fatalf("an active recording did not paint its REC clock: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "停止錄影 (Ctrl+R)"); !ok {
		t.Fatalf("an active recording did not flip the toolbar button to stop: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); ok {
		t.Fatalf("an active recording still offered the start button: %v", view.Texts())
	}

	// The toolbar hides on idle, the REC pill must not.
	a.prefs.BarHideSeconds = 3
	a.barVisible = false
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "停止錄影 (Ctrl+R)"); ok {
		t.Fatalf("the toolbar did not hide: %v", view.Texts())
	}
	if !view.HasText("REC 0:12") {
		t.Fatalf("the REC badge vanished with the toolbar: %v", view.Texts())
	}

	// Past an hour the pill clock grows an hours field.
	a.prefs.BarHideSeconds = 0
	a.barVisible = true
	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: recPath, ElapsedMs: 3661000, Bytes: 2048}))
	view.Frame()
	if !view.HasText("REC 1:01:01") {
		t.Fatalf("an hourly recording clock rendered wrong: %v", view.Texts())
	}
	if !view.HasText("1:01:01") {
		t.Fatalf("an active recording toolbar pill lost its elapsed clock: %v", view.Texts())
	}
	if !view.HasText("2 KiB") || !view.HasText(filepath.Base(recPath)) {
		t.Fatalf("an active recording badge lost size or filename: %v", view.Texts())
	}

	// Compact windows keep the REC clock and file size while omitting the
	// filename row so the badge stays small over the picture.
	view.SetSize(640, 420)
	view.Frame()
	if !view.HasText("REC 1:01:01") || !view.HasText("2 KiB") {
		t.Fatalf("compact recording badge lost clock or size: %v", view.Texts())
	}
	if view.HasText(filepath.Base(recPath)) {
		t.Fatalf("compact recording badge should omit the filename row: %v", view.Texts())
	}
}

// While recording, the expanded live-rec pill keeps the toolbar height steady
// and Android still folds navigation into More instead of squeezing the meta
// line or device name.
func TestRecordingPillHeightAndAndroidFold(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	base := recordTestBase()
	base.Sender = "Pixel 9 Pro XL"
	base.Android.Device = base.Sender
	base.Android.Audio = false
	base.Android.DisplayOff = true
	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261222-030112.mp4")

	a.applySnapshot(recordSnap(base, &RecordingState{}))
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	idleBtn, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)")
	if !ok {
		t.Fatalf("idle Android bar lost record button: %v", view.Texts())
	}

	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: recPath, ElapsedMs: 3661000, Bytes: 5 << 20}))
	view.Frame()
	recBtn, ok := view.AccessByRole(ui.RoleButton, "停止錄影 (Ctrl+R)")
	if !ok {
		t.Fatalf("active Android bar lost stop pill: %v", view.Texts())
	}
	if recBtn.Bounds.H < 28 || recBtn.Bounds.H != idleBtn.Bounds.H {
		t.Fatalf("recording pill height = %.1f, want %.1f (>= 28)", recBtn.Bounds.H, idleBtn.Bounds.H)
	}
	if !view.HasText("1:01:01") || !view.HasText("REC 1:01:01") || !view.HasText("5.0 MiB") {
		t.Fatalf("active recording lost clock or size: %v", view.Texts())
	}

	// Just wide enough for idle wide Android, too tight once the 1:01:01 pill
	// expands: Android must fold into More rather than truncating the meta line.
	meta := "1080x2400 · 60 fps · Android · 無音訊 · 熄屏"
	measure := func(text, font string, size float32, weight int) float32 {
		var w float32
		mv := ui.NewTester(func(c *ui.Context) {
			w, _ = c.MeasureText(0, ui.Span{Text: text, Font: font, Size: size, Weight: weight})
			ui.Text(c, "x")
		}, 400, 300)
		mv.Frame()
		return w
	}
	senderNat := measure(base.Sender, fontText, 13.5, 600)
	metaNat := measure(meta, fontMono, 12.5, 0)
	sepW := measure("·", fontText, 12.5, 0) + 6
	idleWideMin := int(barRestWideAndroid+min(senderNat, 160)+sepW+6+min(metaNat, 340)) + 29
	view.SetSize(idleWideMin, 800)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleMenuButton, "更多"); !ok {
		t.Fatalf("%d DIP: recording pill did not fold Android nav into More", idleWideMin)
	}
	metaRect, ok := view.Find(meta)
	if !ok || metaRect.W < min(metaNat, 340)-1 {
		t.Fatalf("%d DIP: meta line squeezed while recording: ok=%v rect=%+v natural=%.1f", idleWideMin, ok, metaRect, metaNat)
	}
	if !view.HasText("REC 1:01:01") || !view.HasText("5.0 MiB") {
		t.Fatalf("%d DIP: folded recording lost persistent badge: %v", idleWideMin, view.Texts())
	}
}

// Ctrl+R toggles recording only on the live screen, and the demo guard
// answers on the toast instead of touching a sidecar.
func TestRecordShortcutDemoAndPhaseGate(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	a.applySnapshot(recordSnap(recordTestBase(), &RecordingState{}))
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()

	view.Key(ui.Ctrl, ui.KeyR)
	view.Frame()
	if !view.HasText("預覽模式無法錄影") {
		t.Fatalf("Ctrl+R on the live screen did not reach the recording toggle: %v", view.Texts())
	}
	view.Advance(5 * time.Second)
	view.Frame()
	if view.HasText("預覽模式無法錄影") {
		t.Fatalf("the recording toast did not expire: %v", view.Texts())
	}

	// On the waiting screen Ctrl+R is not a recording shortcut.
	base := recordTestBase()
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &base})
	view.Frame()
	view.Key(ui.Ctrl, ui.KeyR)
	view.Frame()
	if a.pendingToast != "" || view.HasText("預覽模式無法錄影") {
		t.Fatalf("Ctrl+R away from the live screen fired: toast=%q texts=%v", a.pendingToast, view.Texts())
	}
}

// In the compact layout the record control lives in the More menu, wired to
// the same toggle (the demo guard proves the row's click path).
func TestRecordInCompactMoreMenu(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	base := recordTestBase()
	base.Source = "airplay"
	base.Android = nil
	a.applySnapshot(recordSnap(base, &RecordingState{}))
	view := ui.NewTester(a.view, 640, 420)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); ok {
		t.Fatalf("the compact bar kept a dedicated record button: %v", view.Texts())
	}
	if err := view.Click("更多"); err != nil {
		t.Fatalf("the compact bar lost its More button: %v", err)
	}
	view.Frame()
	if err := view.Click("開始錄影"); err != nil {
		t.Fatalf("the compact More menu has no record row: %v", view.Texts())
	}
	view.Frame()
	if !view.HasText("預覽模式無法錄影") {
		t.Fatalf("the compact More record row is not wired to the toggle: %v", view.Texts())
	}
}

// On a narrow Android window the record button folds into More alongside the
// navigation controls, and an active recording is announced there as stop.
func TestRecordInNarrowAndroidMoreMenu(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	base := recordTestBase()
	// The widest Android meta ("無音訊 · 熄屏") keeps the 900 DIP capsule in the
	// narrow layout, where the navigation and recording fold into More.
	base.Android.Audio = false
	base.Android.DisplayOff = true
	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261221-120000.mkv")
	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: recPath, ElapsedMs: 5000}))
	view := ui.NewTester(a.view, 900, 540)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "開始錄影 (Ctrl+R)"); ok {
		t.Fatalf("the narrow Android bar kept a dedicated record button: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "停止錄影 (Ctrl+R)"); ok {
		t.Fatalf("the narrow Android bar kept a dedicated stop button: %v", view.Texts())
	}
	if !view.HasText("REC 0:05") {
		t.Fatalf("the narrow Android screen lost its REC pill: %v", view.Texts())
	}
	if err := view.Click("更多"); err != nil {
		t.Fatalf("the narrow Android bar lost its More button: %v", err)
	}
	view.Frame()
	if err := view.Click("停止錄影"); err != nil {
		t.Fatalf("the narrow Android More menu has no stop row: %v", view.Texts())
	}
	view.Frame()
	if !view.HasText("預覽模式無法錄影") {
		t.Fatalf("the narrow Android More record row is not wired to the toggle: %v", view.Texts())
	}
}

// Ending a recording is announced exactly once per Seq: with a saved file as
// a toast carrying "開啟資料夾", with a receiver note as the reason, and with
// neither as a plain refusal (no empty file).
func TestRecordingEndedToastFromSnapshot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "recordings")
	name := "MirrPane-20261221-120000.mkv"
	recPath := filepath.Join(dir, name)
	base := recordTestBase()

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: recPath}))

	// Clean save: file, duration and size.
	a.applySnapshot(recordSnap(base, &RecordingState{
		Path: recPath, ElapsedMs: 125000, Bytes: 5 << 20, Seq: 1,
	}))
	ta := a.pendingToastAction
	if ta == nil {
		t.Fatalf("a finished recording set no action toast (pending=%q)", a.pendingToast)
	}
	if want := "已儲存錄影：" + name + "（2:05 · 5.0 MiB）"; ta.msg != want {
		t.Fatalf("finished toast = %q, want %q", ta.msg, want)
	}
	if ta.label != "開啟資料夾" || ta.folder != dir {
		t.Fatalf("finished toast action = %+v, want folder %q", ta, dir)
	}
	if a.pendingToast != "" {
		t.Fatalf("finished recording also queued a plain toast: %q", a.pendingToast)
	}

	// The receiver keeps reporting the same finished record; it must not be
	// announced again.
	a.pendingToastAction = nil
	a.applySnapshot(recordSnap(base, &RecordingState{
		Path: recPath, ElapsedMs: 125000, Bytes: 5 << 20, Seq: 1,
	}))
	if a.pendingToastAction != nil || a.pendingToast != "" {
		t.Fatalf("the same finished record was announced twice: action=%+v toast=%q", a.pendingToastAction, a.pendingToast)
	}

	// Ended by the receiver with a reason, but the file was saved.
	a.applySnapshot(recordSnap(base, &RecordingState{
		Path: recPath, ElapsedMs: 4000, Bytes: 3 << 10, Seq: 2, Note: "畫面格式變更，已自動結束錄影",
	}))
	ta = a.pendingToastAction
	if ta == nil {
		t.Fatalf("a noted end with a saved file set no action toast (pending=%q)", a.pendingToast)
	}
	if want := "錄影已結束：畫面格式變更，已自動結束錄影（已儲存 " + name + "）"; ta.msg != want {
		t.Fatalf("noted end toast = %q, want %q", ta.msg, want)
	}
	if ta.label != "開啟資料夾" || ta.folder != dir {
		t.Fatalf("noted end toast action = %+v, want folder %q", ta, dir)
	}

	// Ended with no file at all: the note is the whole message and there is
	// no folder to open.
	a.pendingToastAction = nil
	a.applySnapshot(recordSnap(base, &RecordingState{Seq: 3, Note: "沒有收到可錄製的內容"}))
	if a.pendingToastAction != nil {
		t.Fatalf("a recording with no file offered a folder: %+v", a.pendingToastAction)
	}
	if want := "錄影已結束：沒有收到可錄製的內容"; a.pendingToast != want {
		t.Fatalf("empty recording toast = %q, want %q", a.pendingToast, want)
	}

	// A file with no duration or size metadata still announces the name.
	a.pendingToast = ""
	a.applySnapshot(recordSnap(base, &RecordingState{Path: recPath, Seq: 4}))
	ta = a.pendingToastAction
	if ta == nil || ta.msg != "已儲存錄影："+name {
		t.Fatalf("file-only end toast = %+v, want name only", ta)
	}
}

func TestFormatRecordClockAndBytes(t *testing.T) {
	for ms, want := range map[int64]string{
		-5000:    "0:00",
		0:        "0:00",
		999:      "0:00",
		59000:    "0:59",
		60000:    "1:00",
		125000:   "2:05",
		3599000:  "59:59",
		3600000:  "1:00:00",
		3661000:  "1:01:01",
		36000000: "10:00:00",
	} {
		if got := formatRecordClock(ms); got != want {
			t.Errorf("formatRecordClock(%d) = %q, want %q", ms, got, want)
		}
	}
	for n, want := range map[uint64]string{
		0:             "0 B",
		1023:          "1023 B",
		1024:          "1 KiB",
		3 << 10:       "3 KiB",
		1048575:       "1.0 MiB", // rounds to 1024 KiB: carry into MiB
		1048064:       "1.0 MiB",
		1048063:       "1023 KiB",
		5 << 20:       "5.0 MiB",
		5<<20 + 1<<19: "5.5 MiB",
		(1 << 30) - 1: "1.00 GiB", // rounds to 1024.0 MiB: carry into GiB
		1 << 30:       "1.00 GiB",
		5<<30 + 1<<28: "5.25 GiB",
	} {
		if got := formatRecordBytes(n); got != want {
			t.Errorf("formatRecordBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// The sidecar's recording calls use the record.start and record.stop methods
// and surface receiver refusals as errors.
func TestSidecarRecordRequests(t *testing.T) {
	type call struct{ method, params string }
	var mu sync.Mutex
	var calls []call
	conflict := false
	reply := `{"path":"C:\\rec\\MirrPane-20261221-120000.mkv"}`
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		mu.Lock()
		calls = append(calls, call{method, string(params)})
		fail, body := conflict, reply
		mu.Unlock()
		if fail {
			return nil, airplayrpc.Conflict("%s", body)
		}
		return json.RawMessage(body), nil
	})

	path, err := s.StartRecording("", "", "", "")
	if err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	if path != `C:\rec\MirrPane-20261221-120000.mkv` {
		t.Fatalf("StartRecording path = %q", path)
	}
	if err := s.StopRecording(); err != nil {
		t.Fatalf("StopRecording: %v", err)
	}
	// A folder chosen in the settings travels in the method params.
	if _, err := s.StartRecording(`D:\rec`, "", "", ""); err != nil {
		t.Fatalf("StartRecording with folder: %v", err)
	}
	// The chosen format and quality travel beside the folder; any subset is fine.
	if _, err := s.StartRecording(`D:\rec`, "mkv", "", ""); err != nil {
		t.Fatalf("StartRecording with folder and format: %v", err)
	}
	if _, err := s.StartRecording("", "mp4", "", ""); err != nil {
		t.Fatalf("StartRecording with format: %v", err)
	}
	if _, err := s.StartRecording("", "", "standard", ""); err != nil {
		t.Fatalf("StartRecording with quality: %v", err)
	}
	if _, err := s.StartRecording(`D:\rec`, "mp4", "small", ""); err != nil {
		t.Fatalf("StartRecording with folder, format and quality: %v", err)
	}
	// A custom file name template travels as "name"; empty leaves it out.
	if _, err := s.StartRecording(`D:\rec`, "mp4", "small", "clip-{date}"); err != nil {
		t.Fatalf("StartRecording with name template: %v", err)
	}

	// A receiver refusal reaches the caller as the receiver's message.
	mu.Lock()
	conflict, reply = true, "目前沒有在錄影"
	mu.Unlock()
	if err := s.StopRecording(); err == nil || !strings.Contains(err.Error(), "目前沒有在錄影") {
		t.Fatalf("StopRecording conflict error = %v", err)
	}
	mu.Lock()
	conflict, reply = false, `{}`
	mu.Unlock()
	if _, err := s.StartRecording("", "", "", ""); err == nil {
		t.Fatal("StartRecording accepted a response without a path")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 10 {
		t.Fatalf("sidecar made %d record calls, want 10: %+v", len(calls), calls)
	}
	for i, want := range []call{
		{"record.start", ""},
		{"record.stop", ""},
		{"record.start", `{"dir":"D:\\rec"}`},
		{"record.start", `{"dir":"D:\\rec","format":"mkv"}`},
		{"record.start", `{"format":"mp4"}`},
		{"record.start", `{"quality":"standard"}`},
		{"record.start", `{"dir":"D:\\rec","format":"mp4","quality":"small"}`},
		{"record.start", `{"dir":"D:\\rec","format":"mp4","name":"clip-{date}","quality":"small"}`},
		{"record.stop", ""},
		{"record.start", ""},
	} {
		if calls[i] != want {
			t.Fatalf("record call %d = %+v, want %+v", i, calls[i], want)
		}
	}
}

// Clicking the live toolbar's record button drives sidecar StartRecording,
// announces the saved file name, and once the receiver reports the recording
// active the button switches to StopRecording.
func TestRecordToolbarCallsSidecar(t *testing.T) {
	type call struct{ method, params string }
	var mu sync.Mutex
	var calls []call
	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261221-120000.mkv")
	a := recordingToggleTestApp(t, func(method string, params json.RawMessage) (any, error) {
		mu.Lock()
		calls = append(calls, call{method, string(params)})
		mu.Unlock()
		switch method {
		case "record.start":
			return map[string]string{"path": recPath}, nil
		case "record.stop":
			return map[string]bool{"ok": true}, nil
		}
		return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
	})
	a.barVisible = true
	a.prefs.BarHideSeconds = 0
	chosenDir := filepath.Join(t.TempDir(), "我的錄影")
	a.prefs.RecordDir = chosenDir
	// The sidecar goroutines' toasts are queued and applied on the test
	// goroutine, as the window's Update would apply them on the UI thread.
	drain := queueTestUI(a)
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if err := view.Click("開始錄影 (Ctrl+R)"); err != nil {
		t.Fatalf("the live toolbar lost its record button: %v", err)
	}
	waitFor(t, "the start recording request", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) >= 1
	})
	// The start toast is queued from the sidecar goroutine and may land either
	// before or after the tester's click frames render; render until it shows.
	wantToast := "開始錄影：" + filepath.Base(recPath)
	deadline := time.Now().Add(5 * time.Second)
	shown := false
	for time.Now().Before(deadline) {
		drain()
		view.Frame()
		if view.HasText(wantToast) {
			shown = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !shown {
		mu.Lock()
		got := append([]call(nil), calls...)
		mu.Unlock()
		t.Fatalf("start recording toast not shown: pendingToast=%q calls=%v", a.pendingToast, got)
	}

	// The receiver now reports the recording active; click Stop.
	base := *a.snap.State
	base.Recording = &RecordingState{Active: true, Path: recPath, ElapsedMs: 1500, Bytes: 1024}
	a.applySnapshot(recordSnap(base, base.Recording))
	a.pendingToast = ""
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleButton, "停止錄影 (Ctrl+R)"); !ok {
		t.Fatalf("the active live toolbar did not offer stop: %v", view.Texts())
	}
	if err := view.Click("停止錄影 (Ctrl+R)"); err != nil {
		t.Fatalf("clicking stop failed: %v", err)
	}
	waitFor(t, "the stop recording request", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) >= 2
	})

	mu.Lock()
	defer mu.Unlock()
	wantBody, _ := json.Marshal(map[string]string{"dir": chosenDir, "format": "mp4", "quality": "high"})
	if calls[0] != (call{"record.start", string(wantBody)}) {
		t.Fatalf("first record call = %+v, want record.start with dir+format+quality %s", calls[0], wantBody)
	}
	if calls[1] != (call{"record.stop", ""}) {
		t.Fatalf("second record call = %+v, want record.stop", calls[1])
	}
}

// The REC pill is a read-out like the HUD: IgnoreInput must keep the whole
// pill — dot and clock text included — out of hit-testing, so a double click
// over it still reaches the picture and toggles fullscreen.
func TestRecordBadgePassesPointerThrough(t *testing.T) {
	a, view := liveTestApp(t)
	a.prefs.BarHideSeconds = 0
	a.barVisible = true
	a.fullscreen = false
	// The REC pill is a read-out like the HUD: IgnoreInput must keep the whole
	// badge — dot, clock, size and filename — out of hit-testing, so a double
	// click over any part still reaches the picture and toggles fullscreen.
	base := *a.snap.State
	recPath := filepath.Join(t.TempDir(), "recordings", "MirrPane-20261221-120000.mkv")
	a.applySnapshot(recordSnap(base, &RecordingState{Active: true, Path: recPath, ElapsedMs: 5000, Bytes: 4096}))
	view.Frame()
	for _, part := range []string{"REC 0:05", "4 KiB", "MirrPane-20261221-120000.mkv"} {
		a.fullscreen = false
		view.Frame()
		rect, ok := view.Find(part)
		if !ok {
			t.Fatalf("REC badge part %q missing: %v", part, view.Texts())
		}
		bx, by := rect.X+rect.W/2, rect.Y+rect.H/2
		view.Move(bx, by)
		view.ClickAt(bx, by)
		view.ClickAt(bx, by)
		if !a.fullscreen {
			t.Fatalf("double-clicking the REC badge %q at (%.0f,%.0f) did not toggle fullscreen", part, bx, by)
		}
	}
}

// Restarting the receiver kills the sidecar process, so an open recording must
// be stopped and finalized first, and its ending announced: the new receiver
// starts at Seq 0 and never reports the old recording.
func TestRestartReceiverFinalizesRecordingFirst(t *testing.T) {
	dir := newFakeInstallDir(t)
	f := installFakeSidecar(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, "recordings"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "recording"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newMirrPaneApp(dir, &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	a.sidecar.Start()
	waitFor(t, "the fake receiver ready event", func() bool {
		drain()
		a.sidecar.mu.Lock()
		defer a.sidecar.mu.Unlock()
		return a.sidecar.rpc != nil && a.sidecar.ready
	})
	if !a.restartReceiver(nil, "已套用設定") {
		t.Fatal("restartReceiver refused to start")
	}
	waitFor(t, "the restart to finish", func() bool {
		drain()
		return !a.restarting
	})
	ta := a.pendingToastAction
	if ta == nil {
		t.Fatalf("restart with an open recording produced no saved-file toast (pending=%q)", a.pendingToast)
	}
	wantName := "MirrPane-fake.mkv"
	if !strings.Contains(ta.msg, "已儲存錄影："+wantName) {
		t.Fatalf("restart toast = %q, want the saved recording %q", ta.msg, wantName)
	}
	if want := filepath.Join(dir, "recordings"); ta.folder != want {
		t.Fatalf("restart toast folder = %q, want %q", ta.folder, want)
	}
	if n := f.launchesCount(); n != 2 {
		t.Fatalf("fake sidecar launched %d times, want 2 (start + restart)", n)
	}
}

// Without a recording the restart keeps its own message.
func TestRestartReceiverWithoutRecordingKeepsMessage(t *testing.T) {
	dir := newFakeInstallDir(t)
	installFakeSidecar(t, dir)
	a := newMirrPaneApp(dir, &stillPicture{}, false)
	t.Cleanup(a.shutdown)
	drain := queueTestUI(a)
	a.sidecar.Start()
	waitFor(t, "the fake receiver ready event", func() bool {
		drain()
		a.sidecar.mu.Lock()
		defer a.sidecar.mu.Unlock()
		return a.sidecar.rpc != nil && a.sidecar.ready
	})
	if !a.restartReceiver(nil, "已套用設定") {
		t.Fatal("restartReceiver refused to start")
	}
	waitFor(t, "the restart to finish", func() bool {
		drain()
		return !a.restarting
	})
	if a.pendingToastAction != nil {
		t.Fatalf("restart without a recording offered a folder: %+v", a.pendingToastAction)
	}
	if a.pendingToast != "已套用設定" {
		t.Fatalf("restart toast = %q, want the restart message", a.pendingToast)
	}
}

// Closing the window right after pressing record (before the next snapshot
// poll reports it active) must still ask the receiver to finish the file: the
// sidecar is killed, not asked to quit.
func TestShutdownFinalizesRecordingBeforeSnapshot(t *testing.T) {
	var mu sync.Mutex
	stops := 0
	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, false)
	a.audioSynced = true
	st := defaultReceiverState()
	st.Status = "live"
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &st}) // no Recording yet
	attachFakeReceiver(t, a.sidecar, func(method string, params json.RawMessage) (any, error) {
		if method == "record.stop" {
			mu.Lock()
			stops++
			mu.Unlock()
			return map[string]bool{"ok": true}, nil
		}
		return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
	})
	a.shutdown()

	mu.Lock()
	got := stops
	mu.Unlock()
	if got != 1 {
		t.Fatalf("shutdown sent %d record stop requests, want 1", got)
	}
}
