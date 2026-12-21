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

func TestSettingsObsOutputStatesAndCopy(t *testing.T) {
	const obsURL = "http://127.0.0.1:47821/live.flv"

	a := newMirrPaneApp(t.TempDir(), &stillPicture{}, true)
	t.Cleanup(a.shutdown)
	a.settingsTab = 0
	a.openSettings()

	// obsUrl empty: not started, no copy button.
	empty := guardWaitingState()
	empty.ObsURL = ""
	empty.ObsClients = 0
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &empty})
	view := ui.NewTester(a.view, 1280, 800)
	view.Frame()
	if !view.HasText("OBS 輸出") || !view.HasText("OBS 輸出未啟動") {
		t.Fatalf("empty obsUrl did not show not-started status: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "複製網址"); ok {
		t.Fatalf("empty obsUrl still offered 複製網址: %v", view.Texts())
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
	if !view.HasText("OBS 新增「媒體來源」→ 取消勾選「本機檔案」→ 在「輸入」貼上網址（請先開始鏡像）。取得原始 H.264 + AAC 串流；AirPlay 中途開始時以高品質重編碼。") {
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

	// obsClients = 1: connected status.
	connected := waiting
	connected.ObsClients = 1
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &connected})
	view.Frame()
	if !view.HasText("OBS 已連線") {
		t.Fatalf("obsClients=1 did not show connected status: %v", view.Texts())
	}

	// obsClients = 2: connected status with count.
	multi := waiting
	multi.ObsClients = 2
	a.applySnapshot(Snapshot{Phase: PhaseWaiting, State: &multi})
	view.Frame()
	if !view.HasText("OBS 已連線（2）") {
		t.Fatalf("obsClients=2 did not show client count: %v", view.Texts())
	}

	// Populated OBS URL still fits the default 1280×800 settings dialog without clipping.
	for _, name := range []string{"複製網址", "開啟", "變更…", "截圖資料夾", "清除信任裝置", "重設配對身分"} {
		info, ok := view.AccessByRole(ui.RoleButton, name)
		if !ok || info.Bounds.H < 30 {
			t.Fatalf("%q is clipped with obsUrl populated: ok=%v bounds=%+v", name, ok, info.Bounds)
		}
	}
	sw, ok := view.AccessByRole(ui.RoleSwitch, "連線期間保持手機清醒")
	if !ok || sw.Bounds.H < 28 {
		t.Fatalf("keep-awake switch is clipped with obsUrl populated: ok=%v bounds=%+v", ok, sw.Bounds)
	}

	// Receiver offline (State == nil) shows not-started cleanly without panicking.
	a.applySnapshot(Snapshot{Phase: PhaseBooting, Message: "正在啟動接收器…"})
	view.Frame()
	if !view.HasText("OBS 輸出未啟動") {
		t.Fatalf("nil state did not show not-started status: %v", view.Texts())
	}
	if _, ok := view.AccessByRole(ui.RoleButton, "複製網址"); ok {
		t.Fatalf("nil state still offered 複製網址: %v", view.Texts())
	}
}
