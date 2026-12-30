package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
)

// controlFilePath is the per-install discovery file for CLI control of the
// running UI. It holds the loopback port and a random per-launch bearer token
// and is written with the same user-only ACL as config.json.
func controlFilePath(installDir string) string {
	return filepath.Join(installDir, "config", "control.json")
}

type controlInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

type controlRequest struct {
	Command string `json:"command"`
}

type controlResponse struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	Status  any    `json:"status,omitempty"`
}

// isControlPIDAlive reports whether the PID recorded in control.json belongs
// to a running instance of MirrPane; overridden on Windows in proc_windows.go.
var isControlPIDAlive = func(pid int) bool { return pid > 0 }

func newControlToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// startControlServer starts the localhost command listener for the running
// instance and publishes its port and token. Runs on the UI thread.
func (a *mirrpaneApp) startControlServer() {
	if a.demo || a.controlSrv != nil {
		return
	}
	token, err := newControlToken()
	if err != nil {
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	path := controlFilePath(a.installDir)
	info := controlInfo{Port: ln.Addr().(*net.TCPAddr).Port, Token: token, PID: os.Getpid()}
	data, err := json.Marshal(info)
	if err != nil {
		_ = ln.Close()
		return
	}
	if err := config.WritePrivateFile(path, append(data, '\n')); err != nil {
		_ = ln.Close()
		return
	}
	srv := &http.Server{
		Handler:           a.controlHandler(path, token),
		ReadHeaderTimeout: 5 * time.Second,
	}
	a.controlSrv = srv
	a.controlPath = path
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			// The listener closing during shutdown is expected.
		}
	}()
}

func (a *mirrpaneApp) stopControlServer() {
	if a.controlSrv != nil {
		_ = a.controlSrv.Close()
		a.controlSrv = nil
	}
	if a.controlPath != "" {
		_ = os.Remove(a.controlPath)
		a.controlPath = ""
	}
}

func (a *mirrpaneApp) controlHandler(path, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/control" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var req controlRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		resp := a.runControlCommand(req.Command)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// runControlCommand runs one command on the UI thread and waits briefly for
// its result, so status and validation errors reflect current UI state.
func (a *mirrpaneApp) runControlCommand(command string) controlResponse {
	if a.closed.Load() {
		return controlResponse{Error: tr("MirrPane 正在關閉")}
	}
	var resp controlResponse
	var aborted atomic.Bool
	done := make(chan struct{})
	if !a.dispatchControlUI(func() {
		defer close(done)
		if aborted.Load() || a.closed.Load() {
			return
		}
		resp = a.applyControlCommand(command)
	}) {
		return controlResponse{Error: tr("MirrPane 正在關閉")}
	}
	select {
	case <-done:
		if aborted.Load() || a.closed.Load() {
			return controlResponse{Error: tr("MirrPane 正在關閉")}
		}
		return resp
	case <-time.After(2 * time.Second):
		aborted.Store(true)
		return controlResponse{Error: tr("MirrPane 沒有回應")}
	}
}

func (a *mirrpaneApp) applyControlCommand(command string) controlResponse {
	status := func(msg string) controlResponse {
		return controlResponse{OK: true, Message: msg, Status: a.controlStatus()}
	}
	switch command {
	case "status":
		return controlResponse{OK: true, Status: a.controlStatus()}
	case "show":
		a.showMainWindow()
		return controlResponse{OK: true, Message: tr("已顯示視窗")}
	case "hide":
		if a.win != nil && !a.win.IsDestroyed() {
			a.win.Hide()
		}
		return controlResponse{OK: true, Message: tr("已隱藏視窗")}
	case "toggle-record":
		if a.snap.Phase != PhaseLive {
			return controlResponse{Error: tr("目前沒有進行中的鏡像")}
		}
		a.toggleRecording()
		return status(tr("已切換錄影"))
	case "start-record":
		if a.snap.Phase != PhaseLive {
			return controlResponse{Error: tr("目前沒有進行中的鏡像")}
		}
		if a.recordingActive() {
			return controlResponse{Error: tr("已在錄影中")}
		}
		if a.recordingConverting() {
			return controlResponse{Error: tr("正在轉換上一段錄影，請稍候")}
		}
		a.toggleRecording()
		return status(tr("已開始錄影"))
	case "stop-record":
		if !a.recordingActive() {
			return controlResponse{Error: tr("目前沒有進行中的錄影")}
		}
		a.toggleRecording()
		return status(tr("已停止錄影"))
	case "screenshot":
		if !a.streaming() || audioOnly(a.snap.State) {
			return controlResponse{Error: tr("目前沒有可截圖的畫面")}
		}
		a.takeSnapshot()
		return controlResponse{OK: true, Message: tr("已擷取截圖")}
	case "disconnect":
		if a.androidActive() {
			a.disconnectAndroid()
			return status(tr("已中斷 Android 連線"))
		}
		if !a.streaming() {
			return controlResponse{Error: tr("目前沒有連線")}
		}
		a.disconnect()
		return status(tr("已中斷連線"))
	case "mute", "unmute":
		wantMuted := command == "mute"
		if a.prefs.Muted != wantMuted {
			a.toggleMute()
		}
		return status(tr("已切換靜音"))
	}
	return controlResponse{Error: tr("未知的指令：") + command}
}

// controlStatus is the concise machine-readable state for scripts.
func (a *mirrpaneApp) controlStatus() map[string]any {
	st := map[string]any{
		"version": appVersion,
		"phase":   a.snap.Phase.String(),
		"muted":   a.prefs.Muted,
		"volume":  a.prefs.Volume,
	}
	if s := a.snap.State; s != nil {
		st["source"] = s.Source
		st["sender"] = s.Sender
		st["width"] = s.Width
		st["height"] = s.Height
		st["obsUrl"] = s.ObsURL
		st["obsClients"] = s.ObsClients
		if s.Android != nil {
			st["androidPhase"] = s.Android.Phase
			st["androidDevice"] = nonEmpty(s.Android.Device, s.Android.Model)
		}
	}
	if rec := a.recordingState(); rec != nil {
		st["recording"] = rec.Active
		st["converting"] = rec.Converting
		if rec.Path != "" {
			st["recordingPath"] = rec.Path
		}
	} else {
		st["recording"] = false
	}
	return st
}

// sendControlCommand reads the running instance's control file and posts a
// command. It returns the decoded response.
func sendControlCommand(installDir, command string, client *http.Client) (controlResponse, error) {
	data, err := os.ReadFile(controlFilePath(installDir))
	if err != nil {
		return controlResponse{}, errors.New(tr("MirrPane 未在執行"))
	}
	var info controlInfo
	if err := json.Unmarshal(data, &info); err != nil || info.Port <= 0 || info.Token == "" {
		return controlResponse{}, errors.New(tr("MirrPane 控制資訊無效"))
	}
	if !isControlPIDAlive(info.PID) {
		return controlResponse{}, errors.New(tr("MirrPane 未在執行"))
	}
	body, _ := json.Marshal(controlRequest{Command: command})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/control", info.Port), bytes.NewReader(body))
	if err != nil {
		return controlResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+info.Token)
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return controlResponse{}, errors.New(tr("MirrPane 沒有回應"))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return controlResponse{}, fmt.Errorf(tr("控制失敗（HTTP %d）"), resp.StatusCode)
	}
	var out controlResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return controlResponse{}, err
	}
	return out, nil
}
