package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestControlServerStatusAndCommands(t *testing.T) {
	dir := t.TempDir()
	a := newMirrPaneApp(dir, nil, false)
	a.dispatchOverride = func(fn func()) { fn() }
	t.Cleanup(a.shutdown)
	a.audioSynced = true
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{
		Status: "live", Source: "airplay", Sender: "iPhone", Width: 1920, Height: 1080,
		Recording: &RecordingState{Active: true, Path: "C:\\recordings\\a.mp4", ElapsedMs: 1500},
	}})
	a.startControlServer()
	waitFor(t, "control server file", func() bool {
		_, err := os.Stat(controlFilePath(dir))
		return err == nil
	})

	resp, err := sendControlCommand(dir, "status", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.OK {
		t.Fatalf("status failed: %+v", resp)
	}
	raw, _ := json.Marshal(resp.Status)
	var st map[string]any
	_ = json.Unmarshal(raw, &st)
	if st["phase"] != "live" || st["sender"] != "iPhone" || st["recording"] != true {
		t.Fatalf("status = %v", st)
	}

	// A muting command changes the preference through the UI thread.
	resp, err = sendControlCommand(dir, "mute", nil)
	if err != nil || !resp.OK {
		t.Fatalf("mute: %+v, %v", resp, err)
	}
	if !a.prefs.Muted {
		t.Fatal("mute command did not mute")
	}

	// The control endpoint refuses a wrong bearer token.
	data, err := os.ReadFile(controlFilePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var info controlInfo
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(controlRequest{Command: "status"})
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/control", info.Port), bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer wrong")
	client := &http.Client{Timeout: 2 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token status = %d, want 403", res.StatusCode)
	}

	// A raw token without the "Bearer " scheme prefix is also rejected.
	req, _ = http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/control", info.Port), bytes.NewReader(body))
	req.Header.Set("Authorization", info.Token)
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("missing Bearer prefix status = %d, want 403", res.StatusCode)
	}

	// A stale control.json referencing a dead PID is refused before sending.
	origPIDCheck := isControlPIDAlive
	isControlPIDAlive = func(pid int) bool { return false }
	t.Cleanup(func() { isControlPIDAlive = origPIDCheck })
	if _, err := sendControlCommand(dir, "status", nil); err == nil {
		t.Fatal("sendControlCommand accepted a dead PID")
	}
}

func TestControlCommandRefusesOffUIThreadAndClosed(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), nil, false)
	t.Cleanup(a.shutdown)
	// No window attached and no dispatchOverride: must refuse rather than run
	// UI mutations synchronously on the HTTP handler goroutine.
	resp := a.runControlCommand("status")
	if resp.OK || resp.Error == "" {
		t.Fatalf("expected refusal with no live window, got %+v", resp)
	}
}
