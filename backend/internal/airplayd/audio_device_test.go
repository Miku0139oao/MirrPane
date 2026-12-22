package airplayd

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

func newTestAudioDeviceAPI(t *testing.T) (*audioDeviceAPI, string) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	a := newAudioDeviceAPI(cfg, dir, nil)
	a.devicesFn = func() ([]audioout.OutputDevice, error) {
		return []audioout.OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		}, nil
	}
	a.defaultFn = func() (audioout.OutputDevice, error) {
		return audioout.OutputDevice{Name: "Speakers", ID: 0}, nil
	}
	return a, dir
}

func serveAudioDevice(a *audioDeviceAPI, method, path, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	switch path {
	case "/api/audio/devices":
		a.handleList(rec, req)
	case "/api/audio/device":
		a.handleSet(rec, req)
	default:
		http.NotFound(rec, req)
	}
	return rec
}

func decodeAudioDeviceList(t *testing.T, rec *httptest.ResponseRecorder) audioDeviceList {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var body audioDeviceList
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return body
}

func TestAudioDeviceEndpointsListAndPersist(t *testing.T) {
	a, dir := newTestAudioDeviceAPI(t)

	body := decodeAudioDeviceList(t, serveAudioDevice(a, http.MethodGet, "/api/audio/devices", ""))
	if body.Selected != "" || body.Default != "Speakers" || strings.Join(body.Devices, ",") != "Speakers,Headphones" {
		t.Fatalf("initial list = %+v", body)
	}

	body = decodeAudioDeviceList(t, serveAudioDevice(a, http.MethodPost, "/api/audio/device", `{"name":"Headphones"}`))
	if body.Selected != "Headphones" || body.Default != "Speakers" || strings.Join(body.Devices, ",") != "Speakers,Headphones" {
		t.Fatalf("post response = %+v", body)
	}
	if a.selected() != "Headphones" {
		t.Fatalf("selected = %q, want Headphones", a.selected())
	}
	saved, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if saved.AudioDevice != "Headphones" {
		t.Fatalf("persisted AudioDevice = %q, want Headphones", saved.AudioDevice)
	}

	// A fresh handler over the same config directory reports the saved choice.
	b := newAudioDeviceAPI(saved, dir, nil)
	b.devicesFn, b.defaultFn = a.devicesFn, a.defaultFn
	body = decodeAudioDeviceList(t, serveAudioDevice(b, http.MethodGet, "/api/audio/devices", ""))
	if body.Selected != "Headphones" {
		t.Fatalf("reloaded selected = %q, want Headphones", body.Selected)
	}

	// An empty name restores the system default.
	body = decodeAudioDeviceList(t, serveAudioDevice(a, http.MethodPost, "/api/audio/device", `{"name":""}`))
	if body.Selected != "" {
		t.Fatalf("cleared selected = %q, want empty", body.Selected)
	}
	saved, err = config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if saved.AudioDevice != "" {
		t.Fatalf("persisted AudioDevice = %q after clear, want empty", saved.AudioDevice)
	}
}

func TestAudioDeviceEndpointRejectsUnknownDevice(t *testing.T) {
	a, dir := newTestAudioDeviceAPI(t)
	before, err := os.ReadFile(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, body string }{
		{"unknown device", `{"name":"No Such Device"}`},
		{"missing name", `{}`},
		{"wrong type", `{"name":5}`},
		{"unknown field", `{"name":"Headphones","extra":true}`},
		{"trailing data", `{"name":"Headphones"} {"name":""}`},
		{"whitespace name", `{"name":" Speakers "}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveAudioDevice(a, http.MethodPost, "/api/audio/device", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%q)", rec.Code, rec.Body.String())
			}
		})
	}
	if a.selected() != "" {
		t.Fatalf("rejected request changed selection to %q", a.selected())
	}
	after, err := os.ReadFile(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("rejected request rewrote config.json")
	}

	if rec := serveAudioDevice(a, http.MethodPost, "/api/audio/devices", `{"name":"Headphones"}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/audio/devices = %d, want 405", rec.Code)
	}
	if rec := serveAudioDevice(a, http.MethodGet, "/api/audio/device", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/audio/device = %d, want 405", rec.Code)
	}
}

func TestAudioDeviceEndpointsReportEnumerationFailure(t *testing.T) {
	a, _ := newTestAudioDeviceAPI(t)
	a.devicesFn = func() ([]audioout.OutputDevice, error) { return nil, errors.New("winmm unavailable") }
	if rec := serveAudioDevice(a, http.MethodGet, "/api/audio/devices", ""); rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "winmm unavailable") {
		t.Fatalf("GET with failing enumeration = %d %q", rec.Code, rec.Body.String())
	}
	if rec := serveAudioDevice(a, http.MethodPost, "/api/audio/device", `{"name":"Speakers"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST with failing enumeration = %d", rec.Code)
	}
}

func TestAudioDeviceSwitchKeptWhenSaveFails(t *testing.T) {
	a, _ := newTestAudioDeviceAPI(t)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.dir = filepath.Join(blocker, "config")

	rec := serveAudioDevice(a, http.MethodPost, "/api/audio/device", `{"name":"Headphones"}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "save config") {
		t.Fatalf("save failure response = %d %q", rec.Code, rec.Body.String())
	}
	// The running selection is still switched even though persistence failed.
	if a.selected() != "Headphones" {
		t.Fatalf("selected after save failure = %q, want Headphones", a.selected())
	}
	body := decodeAudioDeviceList(t, serveAudioDevice(a, http.MethodGet, "/api/audio/devices", ""))
	if body.Selected != "Headphones" {
		t.Fatalf("GET after save failure selected = %q, want Headphones", body.Selected)
	}
}

func TestAPIStateReportsAudioDevice(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60, AudioDevice: "Headphones"}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil, t.TempDir())
	query := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
		req.Host = "127.0.0.1:54321"
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := query()
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d %s", rec.Code, rec.Body.String())
	}
	var body apiState
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.AudioDevice != "Headphones" {
		t.Fatalf("apiState.AudioDevice = %q, want Headphones", body.AudioDevice)
	}

	// The default selection is omitted from the JSON body.
	cfg.AudioDevice = ""
	rec = query()
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"audioDevice":`) {
		t.Fatalf("empty audioDevice was not omitted: %s", rec.Body.String())
	}
}

func TestAudioDeviceEndpointsThroughAPIHandler(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil, dir)

	request := func(method, path, body, remote string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Host = "127.0.0.1:54321"
		r.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Non-loopback callers are rejected like every other control endpoint.
	if rec := request(http.MethodGet, "/api/audio/devices", "", "192.168.1.20:1234"); rec.Code != http.StatusForbidden {
		t.Fatalf("LAN GET = %d, want 403", rec.Code)
	}
	if rec := request(http.MethodPost, "/api/audio/device", `{"name":""}`, "192.168.1.20:1234"); rec.Code != http.StatusForbidden {
		t.Fatalf("LAN POST = %d, want 403", rec.Code)
	}
	if rec := request(http.MethodPost, "/api/audio/devices", `{"name":""}`, "127.0.0.1:1234"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/audio/devices = %d, want 405", rec.Code)
	}

	// An unknown device is rejected before anything is persisted.
	if rec := request(http.MethodPost, "/api/audio/device", `{"name":"No Such Device"}`, "127.0.0.1:1234"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown device = %d %q", rec.Code, rec.Body.String())
	}

	// Empty name selects the system default and persists without hardware.
	rec := request(http.MethodPost, "/api/audio/device", `{"name":""}`, "127.0.0.1:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("select default = %d %q", rec.Code, rec.Body.String())
	}
	var body audioDeviceList
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Selected != "" || body.Devices == nil {
		t.Fatalf("default selection response = %+v", body)
	}

	// Selecting a device present on this machine persists its exact name.
	devices, err := audioout.OutputDevices()
	if err != nil || len(devices) == 0 {
		t.Skip("no audio output devices to select")
	}
	payload, err := json.Marshal(map[string]string{"name": devices[0].Name})
	if err != nil {
		t.Fatal(err)
	}
	rec = request(http.MethodPost, "/api/audio/device", string(payload), "127.0.0.1:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("select %q = %d %q", devices[0].Name, rec.Code, rec.Body.String())
	}
	body = audioDeviceList{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Selected != devices[0].Name {
		t.Fatalf("selected = %q, want %q", body.Selected, devices[0].Name)
	}
	saved, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if saved.AudioDevice != devices[0].Name {
		t.Fatalf("persisted AudioDevice = %q, want %q", saved.AudioDevice, devices[0].Name)
	}
}
