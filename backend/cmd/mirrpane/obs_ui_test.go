package main

import (
	"encoding/json"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestReceiverStateObsJSON(t *testing.T) {
	state := defaultReceiverState()
	if err := json.Unmarshal([]byte(`{"status":"live","obsUrl":"http://127.0.0.1:47821/live.flv","obsClients":2}`), &state); err != nil {
		t.Fatalf("unmarshal obs fields: %v", err)
	}
	if state.ObsURL != "http://127.0.0.1:47821/live.flv" || state.ObsClients != 2 {
		t.Fatalf("got obsUrl=%q obsClients=%d, want http://127.0.0.1:47821/live.flv and 2", state.ObsURL, state.ObsClients)
	}

	omitted := defaultReceiverState()
	if err := json.Unmarshal([]byte(`{"status":"idle"}`), &omitted); err != nil {
		t.Fatalf("unmarshal omitted obs fields: %v", err)
	}
	if omitted.ObsURL != "" || omitted.ObsClients != 0 {
		t.Fatalf("got obsUrl=%q obsClients=%d, want empty and 0", omitted.ObsURL, omitted.ObsClients)
	}
}

func TestSnapshotUIChangedTracksObs(t *testing.T) {
	baseState := guardWaitingState()
	baseState.ObsURL = "http://127.0.0.1:47821/live.flv"
	baseState.ObsClients = 0
	base := Snapshot{Phase: PhaseWaiting, State: &baseState}

	sameState := baseState
	if snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &sameState}, false) {
		t.Fatal("unchanged obsUrl and obsClients rebuilt the window")
	}

	connectedState := baseState
	connectedState.ObsClients = 1
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &connectedState}, false) {
		t.Fatal("obsClients 0 -> 1 did not count as a UI change")
	}

	twoClientsState := baseState
	twoClientsState.ObsClients = 2
	if !snapshotUIChanged(Snapshot{Phase: PhaseWaiting, State: &connectedState}, Snapshot{Phase: PhaseWaiting, State: &twoClientsState}, false) {
		t.Fatal("obsClients 1 -> 2 did not count as a UI change")
	}

	portChangedState := baseState
	portChangedState.ObsURL = "http://127.0.0.1:49999/live.flv"
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &portChangedState}, false) {
		t.Fatal("obsUrl change did not count as a UI change")
	}

	stoppedState := baseState
	stoppedState.ObsURL = ""
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &stoppedState}, false) {
		t.Fatal("obsUrl disappearing did not count as a UI change")
	}
	if !snapshotUIChanged(Snapshot{Phase: PhaseWaiting, State: &stoppedState}, base, false) {
		t.Fatal("obsUrl appearing did not count as a UI change")
	}
}

// The SRT card follows the polled state: enabling the output, a caller
// connecting and a start error must each redraw the settings window, even
// when no other polled field changed (otherwise the switch stays off until
// some unrelated change, such as a phone connecting, rebuilds the window).
func TestSnapshotUIChangedTracksSRT(t *testing.T) {
	baseState := guardWaitingState()
	base := Snapshot{Phase: PhaseWaiting, State: &baseState}

	sameState := baseState
	if snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &sameState}, false) {
		t.Fatal("unchanged SRT fields rebuilt the window")
	}

	enabledState := baseState
	enabledState.SRTURL = "srt://192.168.1.170:47822"
	enabledState.SRTPort = 47822
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &enabledState}, false) {
		t.Fatal("SRT output turning on did not count as a UI change")
	}

	connectedState := enabledState
	connectedState.SRTClients = 1
	if !snapshotUIChanged(Snapshot{Phase: PhaseWaiting, State: &enabledState}, Snapshot{Phase: PhaseWaiting, State: &connectedState}, false) {
		t.Fatal("SRT caller connecting did not count as a UI change")
	}

	errorState := baseState
	errorState.SRTError = "bind: address already in use"
	if !snapshotUIChanged(base, Snapshot{Phase: PhaseWaiting, State: &errorState}, false) {
		t.Fatal("SRT start error did not count as a UI change")
	}

	portState := enabledState
	portState.SRTURL = "srt://192.168.1.170:47823"
	portState.SRTPort = 47823
	if !snapshotUIChanged(Snapshot{Phase: PhaseWaiting, State: &enabledState}, Snapshot{Phase: PhaseWaiting, State: &portState}, false) {
		t.Fatal("SRT port change did not count as a UI change")
	}
}

// hasExactText reports whether one label's text equals want (HasText is a
// substring match, and the OBS statuses share prefixes).
func hasExactText(view *ui.Tester, want string) bool {
	for _, text := range view.Texts() {
		if text == want {
			return true
		}
	}
	return false
}

func TestSettingsObsOutputStatesAndCopy(t *testing.T) {
	const obsURL = "http://127.0.0.1:47821/live.flv"
	const instructions = "OBS 新增「媒體來源」→ 取消勾選「本機檔案」→ 在「輸入」貼上網址（請先開始鏡像）。「網路緩衝」請設為 0（大於 0 會讓 OBS 重播分析時讀到的畫面，固定多出約 1 秒延遲）；「FFmpeg 選項」可填 fpsprobesize=0，把開始播放前的分析從約 40 個畫面縮到幾個。AirPlay 在 OBS 先連上時直接重送開頭關鍵影格，第一張畫面約 0.05 秒就出現，不用等編碼器；OBS 較晚才連上時改由已在背景預先開啟的高品質編碼器補送關鍵影格。播放器收到第一張關鍵影格後的前 48 張畫面都是關鍵影格（涵蓋 OBS 預設 40 個畫面的分析），之後每 0.25 秒一個（軟體編碼器 0.5 秒），只影響中途加入或中斷後的恢復，不會加在已播放的畫面上。Android 為原始 H.264 直通，在這段期間會持續要求手機補送關鍵影格。"

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 4
	a.openSettings()

	// Receiver running but the listener failed: not started, no copy button.
	empty := guardWaitingState()
	empty.ObsURL = ""
	empty.ObsClients = 0
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &empty})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("OBS 輸出") || !view.HasText("OBS 輸出未啟動") {
		t.Fatalf("empty obsUrl did not show not-started status: %v", view.Texts())
	}
	if !view.HasText("本機 FLV 串流監聽未啟動，請查看接收器日誌或重啟接收器。") {
		t.Fatalf("empty obsUrl did not explain the listener failure: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "複製網址"); ok {
		t.Fatalf("empty obsUrl still offered 複製網址: %v", view.Texts())
	}

	// Receiver still booting: no listener-failure message while starting.
	a.applySnapshot(Snapshot{Phase: PhaseBooting, Message: "正在啟動接收器…"})
	view.Frame()
	if !view.HasText("接收器啟動中…") {
		t.Fatalf("booting state did not show starting status: %v", view.Texts())
	}
	if hasExactText(view, "本機 FLV 串流監聽未啟動，請查看接收器日誌或重啟接收器。") || hasExactText(view, "OBS 輸出未啟動") {
		t.Fatalf("booting state showed a listener failure: %v", view.Texts())
	}

	// Receiver failed to start: plain not-running message, no listener error.
	a.applySnapshot(Snapshot{Phase: PhaseFailed, Error: "boom"})
	view.Frame()
	if !view.HasText("接收器未啟動") || !view.HasText("接收器就緒後會顯示 OBS 輸出網址。") {
		t.Fatalf("failed state did not show receiver-not-running message: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "複製網址"); ok {
		t.Fatalf("nil state still offered 複製網址: %v", view.Texts())
	}

	// obsUrl present, obsClients = 0: URL, waiting status, copy button, instructions.
	waiting := guardWaitingState()
	waiting.ObsURL = obsURL
	waiting.ObsClients = 0
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view.Frame()
	if !view.HasText(obsURL) || !view.HasText("等待 OBS 連線") {
		t.Fatalf("obsUrl waiting state missing URL or status: %v", view.Texts())
	}
	if !view.HasText(instructions) {
		t.Fatalf("OBS setup instructions missing: %v", view.Texts())
	}
	if btn, ok := view.AccessByRole(ui.RoleButton, "複製網址"); !ok || btn.Bounds.H < 28 {
		t.Fatalf("複製網址 button missing or clipped: ok=%v bounds=%+v", ok, btn.Bounds)
	}

	// Clicking 複製網址 writes the URL to the clipboard and shows a toast.
	if err := view.Click("複製網址"); err != nil {
		t.Fatalf("clicking 複製網址: %v", err)
	}
	view.Frame()
	if got := view.Clipboard(); got != obsURL {
		t.Fatalf("clipboard = %q, want %q", got, obsURL)
	}
	if !view.HasText("已複製 " + obsURL) {
		t.Fatalf("copy button did not show toast: %v", view.Texts())
	}

	// OBS connected while nothing is mirrored: not green, says it is waiting.
	idleClient := waiting
	idleClient.ObsClients = 1
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &idleClient})
	view.Frame()
	if !hasExactText(view, "OBS 已連線・等待鏡像") {
		t.Fatalf("idle receiver with a client did not show waiting-for-mirroring status: %v", view.Texts())
	}
	if hasExactText(view, "OBS 已連線") {
		t.Fatalf("idle receiver with a client showed the connected status: %v", view.Texts())
	}

	// obsClients = 1 while mirroring: connected status.
	connected := guardLiveState()
	connected.ObsURL = obsURL
	connected.ObsClients = 1
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &connected})
	view.Frame()
	if !hasExactText(view, "OBS 已連線") {
		t.Fatalf("obsClients=1 did not show connected status: %v", view.Texts())
	}

	// obsClients = 2: connected status with count.
	multi := connected
	multi.ObsClients = 2
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &multi})
	view.Frame()
	if !hasExactText(view, "OBS 已連線（2）") {
		t.Fatalf("obsClients=2 did not show client count: %v", view.Texts())
	}

	// Populated OBS URL still fits the default 1280×800 settings dialog without clipping.
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &waiting})
	view.Frame()
	for _, name := range []string{"複製網址", "開啟", "變更…"} {
		info, ok := view.AccessByRole(ui.RoleButton, name)
		if !ok || info.Bounds.H < 30 {
			t.Fatalf("%q is clipped with obsUrl populated: ok=%v bounds=%+v", name, ok, info.Bounds)
		}
	}
	// The general tab keeps its own actions and the Android switch on screen.
	a.settingsTab = 0
	view.Frame()
	for _, name := range []string{"截圖資料夾", "清除信任裝置", "重設配對身分"} {
		info, ok := view.AccessByRole(ui.RoleButton, name)
		if !ok || info.Bounds.H < 30 {
			t.Fatalf("%q is clipped in the general tab: ok=%v bounds=%+v", name, ok, info.Bounds)
		}
	}
	sw, ok := view.AccessByRole(ui.RoleSwitch, "連線期間保持手機清醒")
	if !ok || sw.Bounds.H < 28 {
		t.Fatalf("keep-awake switch is clipped with obsUrl populated: ok=%v bounds=%+v", ok, sw.Bounds)
	}
}
