package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// snapshots collects what the app would have shown.
type snapshots struct {
	mu   sync.Mutex
	list []Snapshot
}

func (c *snapshots) add(sn Snapshot) {
	c.mu.Lock()
	c.list = append(c.list, sn)
	c.mu.Unlock()
}

func (c *snapshots) last() (Snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.list) == 0 {
		return Snapshot{}, false
	}
	return c.list[len(c.list)-1], true
}

func (c *snapshots) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.list)
}

func newFakeInstallDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func installFakeSidecar(t *testing.T, dir string) *fakeSidecar {
	t.Helper()
	f := &fakeSidecar{dir: dir}
	old := newSidecarCmd
	newSidecarCmd = func(exePath, workDir string, args []string) *exec.Cmd {
		f.mu.Lock()
		f.launches++
		f.mu.Unlock()
		cmd := exec.Command(os.Args[0], "-test.run=^TestFakeSidecarChild$")
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"MIRRPANE_FAKE_SIDECAR=1",
			"MIRRPANE_FAKE_DIR="+dir,
		)
		return cmd
	}
	t.Cleanup(func() { newSidecarCmd = old })
	return f
}

type fakeSidecar struct {
	mu       sync.Mutex
	dir      string
	launches int
}

func (f *fakeSidecar) launchesCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.launches
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSidecarArgsPassMappingAndLogPath(t *testing.T) {
	dir := `C:\MirrPane`
	plain := sidecarArgs(dir, "")
	joined := strings.Join(plain, "\x00")
	if strings.Contains(joined, "-shm") {
		t.Fatalf("empty mapping must not add -shm: %v", plain)
	}
	if strings.Contains(joined, "-api-port") {
		t.Fatalf("the removed HTTP control port flag must not be passed: %v", plain)
	}
	if !strings.Contains(joined, "-parent-pid") {
		t.Fatalf("the child must learn its parent pid: %v", plain)
	}
	if !strings.Contains(joined, filepath.Join(dir, "logs", "airplayd.log")) {
		t.Fatalf("log path missing: %v", plain)
	}

	const mapping = `Local\MirrPaneTestMapping`
	mapped := sidecarArgs(dir, mapping)
	idx := -1
	for i, a := range mapped {
		if a == "-shm" {
			idx = i
		}
	}
	if idx < 0 || idx+1 >= len(mapped) || mapped[idx+1] != mapping {
		t.Fatalf("-shm %q missing from %v", mapping, mapped)
	}
}

func TestEmitDropsStaleGenerations(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)

	s.mu.Lock()
	s.gen = 2
	s.mu.Unlock()

	s.emitFor(1, Snapshot{Phase: PhaseWaiting, Message: "old"})
	s.emitFor(2, Snapshot{Phase: PhaseWaiting, Message: "new"})

	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.emitFor(2, Snapshot{Phase: PhaseWaiting, Message: "after-stop"})

	if col.count() != 1 {
		t.Fatalf("emitted %d snapshots, want 1", col.count())
	}
}

func TestReadyAndSetupEventGeneration(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	s.mu.Lock()
	s.gen = 7
	s.mu.Unlock()

	// An event from a previous launch must not move the current launch.
	s.handleEvent(6, "ready", nil)
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if ready {
		t.Fatal("stale ready event marked the sidecar ready")
	}

	s.handleEvent(7, "ready", nil)
	s.mu.Lock()
	ready = s.ready
	s.mu.Unlock()
	if !ready {
		t.Fatal("ready event did not mark the sidecar ready")
	}

	s.handleEvent(6, "ffmpeg_setup", json.RawMessage(`{"message":"舊的失敗","failed":true}`))
	s.mu.Lock()
	startupErr := s.startupError
	s.mu.Unlock()
	if startupErr != "" {
		t.Fatalf("stale ffmpeg_setup set startup error %q", startupErr)
	}

	fail := json.RawMessage(`{"message":"FFmpeg 初始化失敗","failed":true}`)
	s.handleEvent(7, "ffmpeg_setup", fail)
	s.handleEvent(7, "ffmpeg_setup", fail)
	if col.count() != 1 {
		t.Fatalf("failure reported %d times, want exactly once", col.count())
	}
	last, _ := col.last()
	if last.Phase != PhaseFailed || last.Error != "FFmpeg 初始化失敗" {
		t.Fatalf("unexpected failure snapshot: %+v", last)
	}
}

// The decoder opens in the background after the receiver is ready, so a
// failure can still arrive then; it is reported once as a runtime failure with
// its message, while late progress lines stay ignored.
func TestLateStartupFailureAfterReady(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	s.mu.Lock()
	s.gen = 7
	s.everReached = true
	s.mu.Unlock()

	s.handleEvent(7, "ffmpeg_setup", json.RawMessage(`{"message":"清理中"}`))
	if col.count() != 0 {
		t.Fatalf("progress line after ready emitted a snapshot")
	}
	fail := json.RawMessage(`{"message":"FFmpeg 載入失敗：缺符號","done":true,"failed":true}`)
	s.handleEvent(7, "ffmpeg_setup", fail)
	s.handleEvent(7, "ffmpeg_setup", fail)
	if col.count() != 1 {
		t.Fatalf("late failure reported %d times, want exactly once", col.count())
	}
	last, _ := col.last()
	if last.Phase != PhaseFailed || !last.Runtime || last.Error != "FFmpeg 載入失敗：缺符號" {
		t.Fatalf("unexpected late failure snapshot: %+v", last)
	}
}

func TestCloseBlocksLateStart(t *testing.T) {
	dir := newFakeInstallDir(t)
	f := installFakeSidecar(t, dir)
	s := NewSidecar(dir, nil)

	s.Close()
	s.Start()
	s.Restart()
	s.Close() // idempotent

	if n := f.launchesCount(); n != 0 {
		t.Fatalf("launched %d processes after Close, want 0", n)
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if !closed {
		t.Fatal("Close did not mark the sidecar closed")
	}
	muted := true
	if err := s.SetAudio(&muted, nil); err == nil {
		t.Fatal("SetAudio after Close should fail")
	}
}

func TestUnexpectedExitAfterFirstSuccessReportsFailure(t *testing.T) {
	dir := newFakeInstallDir(t)
	installFakeSidecar(t, dir)
	col := &snapshots{}
	s := NewSidecar(dir, col.add)
	s.mapping = `Local\MirrPaneTestMapping`
	s.Start()
	t.Cleanup(s.Close)

	waitFor(t, "first successful poll", func() bool {
		sn, ok := col.last()
		return ok && sn.Phase == PhaseWaiting && sn.State != nil && sn.State.Name == "fake"
	})

	if err := os.WriteFile(filepath.Join(dir, "exit"), []byte("exit"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "failure after unexpected exit", func() bool {
		sn, ok := col.last()
		return ok && sn.Phase == PhaseFailed && sn.Runtime &&
			strings.Contains(sn.Error, "意外結束") && strings.Contains(sn.Error, "7")
	})

	// After the failure the dead launch must stay quiet: a late poll or exit
	// report would overwrite the failure with stale state.
	before := col.count()
	time.Sleep(500 * time.Millisecond)
	if after := col.count(); after != before {
		t.Fatalf("dead launch emitted %d more snapshots after the failure", after-before)
	}
	s.Stop()
}

func TestConcurrentLifecycleIsSerialized(t *testing.T) {
	dir := newFakeInstallDir(t)
	installFakeSidecar(t, dir)
	s := NewSidecar(dir, nil)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 3 {
			case 0:
				s.Start()
			case 1:
				s.Stop()
			case 2:
				s.Restart()
			}
		}(i)
	}
	wg.Wait()
	s.Close()
}

func TestPostJSONRejectsSupersededLaunch(t *testing.T) {
	var s *Sidecar
	client := newFakeReceiver(t, func(method string, params json.RawMessage) (any, error) {
		// The launch is replaced while the response is in flight.
		s.mu.Lock()
		s.gen++
		s.mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})
	s = NewSidecar(t.TempDir(), nil)
	useFakeReceiver(s, client)

	if err := s.Disconnect(); err == nil || !strings.Contains(err.Error(), "重新啟動") {
		t.Fatalf("Disconnect err = %v, want superseded-launch error", err)
	}
}

func TestTickDropsStateFromSupersededLaunch(t *testing.T) {
	var s *Sidecar
	client := newFakeReceiver(t, func(method string, params json.RawMessage) (any, error) {
		s.mu.Lock()
		s.gen++
		s.mu.Unlock()
		return rawResult(`{"status":"idle","name":"stale"}`), nil
	})

	col := &snapshots{}
	s = NewSidecar(t.TempDir(), col.add)
	useFakeReceiver(s, client)

	s.tickFor(t.Context(), 0)
	if col.count() != 0 {
		t.Fatalf("superseded launch published %d snapshots", col.count())
	}
}

func TestSuccessfulPollReArmsExitReporting(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		return rawResult(`{"status":"idle","name":"ok"}`), nil
	})

	s.mu.Lock()
	// An earlier startup-timeout failure was shown, then the receiver came up.
	s.failureReported = true
	s.mu.Unlock()

	s.tick(t.Context())

	s.mu.Lock()
	failureReported := s.failureReported
	s.mu.Unlock()
	if failureReported {
		t.Fatal("a successful poll must re-arm exit reporting")
	}
	if col.count() != 1 {
		t.Fatalf("emitted %d snapshots, want 1", col.count())
	}
}

func TestExitAfterFailureIsReportedOncePerCause(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	s.mu.Lock()
	s.gen = 5
	s.failureReported = true
	s.mu.Unlock()
	s.emitFor(5, Snapshot{Phase: PhaseFailed, Error: "接收器沒有回應"})

	s.handleExit(5, nil)
	if col.count() != 1 {
		t.Fatalf("already-reported failure re-announced: %v", col.count())
	}

	col2 := &snapshots{}
	s2 := NewSidecar(t.TempDir(), col2.add)
	s2.mu.Lock()
	s2.gen = 5
	s2.everReached = true
	s2.mu.Unlock()
	s2.handleExit(5, nil)
	if col2.count() != 1 {
		t.Fatalf("exit after first success emitted %d snapshots, want 1", col2.count())
	}
	sn, _ := col2.last()
	if sn.Phase != PhaseFailed || !sn.Runtime || !strings.Contains(sn.Error, "意外結束") {
		t.Fatalf("unexpected exit snapshot: %+v", sn)
	}
	s2.mu.Lock()
	gen := s2.gen
	s2.mu.Unlock()
	if gen != 6 {
		t.Fatalf("exit did not advance generation: %d", gen)
	}
}

func TestStartupTimeoutReportedOnceBeforeReady(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	s.mu.Lock()
	s.gen = 3
	s.lastProgress = time.Now().Add(-9 * time.Second)
	s.mu.Unlock()

	s.handlePollError(3)
	if col.count() != 1 {
		t.Fatalf("startup timeout emitted %d snapshots, want 1", col.count())
	}
	sn, _ := col.last()
	if sn.Phase != PhaseFailed || sn.Runtime || sn.Error != "接收器沒有回應" {
		t.Fatalf("unexpected timeout snapshot: %+v", sn)
	}

	// The poll loop keeps ticking while the receiver is not ready yet; the
	// failure must not be re-announced every tick.
	s.handlePollError(3)
	if col.count() != 1 {
		t.Fatalf("timeout re-announced: %d snapshots", col.count())
	}

	// The backend resuming late must still be able to announce readiness.
	s.handleEvent(3, "ready", nil)
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if !ready {
		t.Fatal("late ready event ignored")
	}
}

func TestUnresponsiveReceiverRecoversAfterFirstSuccessfulPoll(t *testing.T) {
	col := &snapshots{}
	s := NewSidecar(t.TempDir(), col.add)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		return rawResult(`{"status":"live"}`), nil
	})
	s.tick(t.Context())
	s.handlePollError(s.gen)
	if col.count() != 1 {
		t.Fatal("a single missed poll cleared the live state")
	}
	s.lastProgress = time.Now().Add(-9 * time.Second)
	s.handlePollError(s.gen)
	s.handlePollError(s.gen)
	if last, _ := col.last(); col.count() != 2 || last.Phase != PhaseFailed || !last.Runtime {
		t.Fatalf("expected one outage notification, got %+v (%d)", last, col.count())
	}
	s.tick(t.Context())
	if last, _ := col.last(); col.count() != 3 || last.Phase != PhaseLive || s.failureReported {
		t.Fatalf("receiver did not recover: %+v (%d)", last, col.count())
	}
	s.lastProgress = time.Now().Add(-9 * time.Second)
	s.handlePollError(s.gen)
	s.handleExit(s.gen, nil)
	if last, _ := col.last(); !last.Runtime || !strings.Contains(last.Error, "意外結束") {
		t.Fatalf("dead receiver still claims to be reconnecting: %+v", last)
	}
}

// TestFakeSidecarChild is the fake receiver process: it speaks the stdio
// control protocol (ready event, state, record.stop), and exits with code 7
// when the test drops an "exit" file next to the install dir. It is skipped
// unless a test spawned it as the sidecar child.
func TestFakeSidecarChild(t *testing.T) {
	if os.Getenv("MIRRPANE_FAKE_SIDECAR") != "1" {
		t.Skip("helper process; spawned by the sidecar lifecycle tests")
	}
	dir := os.Getenv("MIRRPANE_FAKE_DIR")
	if dir == "" {
		os.Exit(9)
	}
	// A "recording" file in dir makes the fake receiver report an active
	// recording that record.stop finishes; the finished record stays in state,
	// as the real receiver keeps it. A "convert" file reports a finished MP4
	// recording whose background conversion is still running; once the file is
	// removed the conversion is done and state reports the converted .mp4 with
	// the next Seq.
	recPath := filepath.Join(dir, "recordings", "MirrPane-fake.mkv")
	mp4Path := filepath.Join(dir, "recordings", "MirrPane-fake.mp4")
	recordingOn := func() bool {
		_, err := os.Stat(filepath.Join(dir, "recording"))
		return err == nil
	}
	convertingOn := func() bool {
		_, err := os.Stat(filepath.Join(dir, "convert"))
		return err == nil
	}
	var recMu sync.Mutex
	recStopped := false
	recSeq := uint64(0)
	convSeen, convDone := false, false

	handler := func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "state":
			recMu.Lock()
			converting := convertingOn()
			if converting {
				convSeen = true
			} else if convSeen && !convDone {
				convDone = true
				recSeq++
			}
			active := recordingOn() && !recStopped
			seq := recSeq
			done := convDone
			recMu.Unlock()
			var rec map[string]any
			switch {
			case converting:
				rec = map[string]any{"converting": true, "path": mp4Path, "elapsedMs": 5000, "bytes": 2048, "seq": seq}
			case active:
				rec = map[string]any{"active": true, "path": recPath, "elapsedMs": 5000, "bytes": 2048, "seq": seq}
			case done:
				rec = map[string]any{"path": mp4Path, "elapsedMs": 5000, "bytes": 2048, "seq": seq}
			case seq > 0:
				rec = map[string]any{"path": recPath, "elapsedMs": 5000, "bytes": 2048, "seq": seq}
			default:
				rec = map[string]any{}
			}
			return map[string]any{
				"status": "idle", "name": "fake", "ip": "127.0.0.1", "port": 7000,
				"targetWidth": 1920, "targetHeight": 1080, "maxFps": 60, "decoderMode": "auto",
				"colorRange": "auto", "scaleFilter": "fast", "audioBuffer": "balanced", "volume": 1,
				"recording": rec,
			}, nil
		case "record.stop":
			recMu.Lock()
			was := recordingOn() && !recStopped
			if was {
				recStopped = true
				recSeq++
			}
			recMu.Unlock()
			if !was {
				return nil, airplayrpc.Conflict("目前沒有在錄影")
			}
			return map[string]bool{"ok": true}, nil
		default:
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
	}
	srv := airplayrpc.NewServer(os.Stdin, os.Stdout, handler)
	_ = srv.Emit("ready", nil)
	go func() { _ = srv.Serve(context.Background()) }()

	for {
		if _, err := os.Stat(filepath.Join(dir, "exit")); err == nil {
			os.Exit(7)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
