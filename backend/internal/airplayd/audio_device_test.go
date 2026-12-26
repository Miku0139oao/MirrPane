package airplayd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

// newTestAudioControl builds a controlAPI over cfg whose audio device
// enumeration is stubbed to Speakers (default) and Headphones.
func newTestAudioControl(t *testing.T, cfg *config.Config, dir string) *controlAPI {
	t.Helper()
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil, withConfigDir(dir))
	api.audio.devicesFn = func() ([]audioout.OutputDevice, error) {
		return []audioout.OutputDevice{
			{Name: "Speakers", ID: 0},
			{Name: "Headphones", ID: 1},
		}, nil
	}
	api.audio.defaultFn = func() (audioout.OutputDevice, error) {
		return audioout.OutputDevice{Name: "Speakers", ID: 0}, nil
	}
	return api
}

// newTestAudioControlWithDir builds a controlAPI over a freshly loaded config
// in a new temp directory. It returns the API and the config directory.
func newTestAudioControlWithDir(t *testing.T) (*controlAPI, string) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return newTestAudioControl(t, cfg, dir), dir
}

func decodeAudioDeviceList(t *testing.T, raw json.RawMessage) audioDeviceList {
	t.Helper()
	var body audioDeviceList
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return body
}

func TestAudioDeviceMethodsListAndPersist(t *testing.T) {
	api, dir := newTestAudioControlWithDir(t)

	body := decodeAudioDeviceList(t, mustControl(t, api, "audio.devices", nil))
	if body.Selected != "" || body.Default != "Speakers" || strings.Join(body.Devices, ",") != "Speakers,Headphones" {
		t.Fatalf("initial list = %+v", body)
	}

	body = decodeAudioDeviceList(t, mustControl(t, api, "audio.device", map[string]string{"name": "Headphones"}))
	if body.Selected != "Headphones" || body.Default != "Speakers" || strings.Join(body.Devices, ",") != "Speakers,Headphones" {
		t.Fatalf("select response = %+v", body)
	}
	if api.audio.selected() != "Headphones" {
		t.Fatalf("selected = %q, want Headphones", api.audio.selected())
	}
	saved, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	if saved.AudioDevice != "Headphones" {
		t.Fatalf("persisted AudioDevice = %q, want Headphones", saved.AudioDevice)
	}

	// A fresh control API over the same config directory reports the saved choice.
	reloaded := newTestAudioControl(t, saved, dir)
	body = decodeAudioDeviceList(t, mustControl(t, reloaded, "audio.devices", nil))
	if body.Selected != "Headphones" {
		t.Fatalf("reloaded selected = %q, want Headphones", body.Selected)
	}

	// An empty name restores the system default.
	body = decodeAudioDeviceList(t, mustControl(t, api, "audio.device", map[string]string{"name": ""}))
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

func TestAudioDeviceMethodRejectsUnknownDevice(t *testing.T) {
	api, dir := newTestAudioControlWithDir(t)
	before, err := os.ReadFile(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, body, wantMsg string }{
		{"unknown device", `{"name":"No Such Device"}`, "unknown audio device"},
		{"missing name", `{}`, "missing 'name'"},
		{"wrong type", `{"name":5}`, "invalid request"},
		{"unknown field", `{"name":"Headphones","extra":true}`, "invalid request"},
		{"trailing data", `{"name":"Headphones"} {"name":""}`, "invalid request"},
		{"whitespace name", `{"name":" Speakers "}`, "unknown audio device"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := controlCall(t, api, "audio.device", tc.body)
			wantControlError(t, err, airplayrpc.CodeBadRequest, tc.wantMsg)
		})
	}
	if api.audio.selected() != "" {
		t.Fatalf("rejected request changed selection to %q", api.audio.selected())
	}
	after, err := os.ReadFile(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("rejected request rewrote config.json")
	}
}

func TestAudioDeviceMethodsReportEnumerationFailure(t *testing.T) {
	api, _ := newTestAudioControlWithDir(t)
	api.audio.devicesFn = func() ([]audioout.OutputDevice, error) { return nil, errors.New("winmm unavailable") }
	_, err := controlCall(t, api, "audio.devices", nil)
	wantControlError(t, err, airplayrpc.CodeInternal, "winmm unavailable")
	_, err = controlCall(t, api, "audio.device", map[string]string{"name": "Speakers"})
	wantControlError(t, err, airplayrpc.CodeInternal, "winmm unavailable")
}

func TestAudioDeviceSwitchKeptWhenSaveFails(t *testing.T) {
	api, _ := newTestAudioControlWithDir(t)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	api.audio.dir = filepath.Join(blocker, "config")

	_, err := controlCall(t, api, "audio.device", map[string]string{"name": "Headphones"})
	wantControlError(t, err, airplayrpc.CodeInternal, "save config")
	// The running selection is still switched even though persistence failed.
	if api.audio.selected() != "Headphones" {
		t.Fatalf("selected after save failure = %q, want Headphones", api.audio.selected())
	}
	body := decodeAudioDeviceList(t, mustControl(t, api, "audio.devices", nil))
	if body.Selected != "Headphones" {
		t.Fatalf("list after save failure selected = %q, want Headphones", body.Selected)
	}
}

func TestControlStateReportsAudioDevice(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60, AudioDevice: "Headphones"}
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil, withConfigDir(t.TempDir()))
	raw := mustControl(t, api, "state", nil)
	var body apiState
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.AudioDevice != "Headphones" {
		t.Fatalf("apiState.AudioDevice = %q, want Headphones", body.AudioDevice)
	}

	// The default selection is omitted from the JSON body.
	cfg.AudioDevice = ""
	raw = mustControl(t, api, "state", nil)
	if strings.Contains(string(raw), `"audioDevice":`) {
		t.Fatalf("empty audioDevice was not omitted: %s", raw)
	}
}

func TestAudioDeviceMethodsThroughControlAPI(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatal(err)
	}
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil, withConfigDir(dir))

	// An unknown device is rejected before anything is persisted.
	_, err = controlCall(t, api, "audio.device", map[string]string{"name": "No Such Device"})
	wantControlError(t, err, airplayrpc.CodeBadRequest, "unknown audio device")

	// Empty name selects the system default and persists without hardware.
	raw := mustControl(t, api, "audio.device", map[string]string{"name": ""})
	var body audioDeviceList
	if err := json.Unmarshal(raw, &body); err != nil {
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
	raw = mustControl(t, api, "audio.device", map[string]string{"name": devices[0].Name})
	body = audioDeviceList{}
	if err := json.Unmarshal(raw, &body); err != nil {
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
