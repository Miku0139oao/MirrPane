package airplayd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

func TestSRTAPITogglesAndPersists(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	info := protocol.NewDeviceInfo("鏡屏", "00:00:00:00:00:01")
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, withConfigDir(dir))

	set := func(params string) srtState {
		t.Helper()
		raw, err := controlCall(t, api, "srt.set", params)
		if err != nil {
			t.Fatalf("srt.set %s: %v", params, err)
		}
		var st srtState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatalf("decode srt.set response: %v (%s)", err, raw)
		}
		return st
	}

	st := set(`{"enabled":true}`)
	if !st.Enabled || st.Port <= 0 {
		t.Fatalf("enable response = %+v, want enabled with a bound port", st)
	}
	if cfg.SRTPort != st.Port {
		t.Fatalf("cfg.SRTPort = %d, want the bound port %d", cfg.SRTPort, st.Port)
	}
	// The port is persisted so the next launch starts the output again.
	reloaded, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.SRTPort != st.Port {
		t.Fatalf("persisted srtPort = %d, want %d", reloaded.SRTPort, st.Port)
	}

	// The state method reports the running output.
	stateRaw := mustControl(t, api, "state", nil)
	var stateBody map[string]any
	if err := json.Unmarshal(stateRaw, &stateBody); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if int(stateBody["srtPort"].(float64)) != st.Port {
		t.Fatalf("state srtPort = %v, want %d", stateBody["srtPort"], st.Port)
	}

	st = set(`{"enabled":false}`)
	if st.Enabled || st.Port != 0 || cfg.SRTPort != 0 {
		t.Fatalf("disable left state %+v, cfg.SRTPort=%d", st, cfg.SRTPort)
	}
	reloaded, err = config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.SRTPort != 0 {
		t.Fatalf("persisted srtPort = %d after disable, want 0", reloaded.SRTPort)
	}
}

func TestSRTAPIRejectsBadRequests(t *testing.T) {
	cfg := &config.Config{}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	info := protocol.NewDeviceInfo("鏡屏", "00:00:00:00:00:01")
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, withConfigDir(t.TempDir()))

	for _, tc := range []struct {
		name   string
		params any
		want   string
	}{
		{"missing enabled", `{}`, "missing 'enabled'"},
		{"unknown field", `{"enabled":true,"extra":1}`, "invalid request"},
		{"malformed params", `nope`, "invalid request"},
		{"omitted params", nil, "missing 'enabled'"},
	} {
		_, err := controlCall(t, api, "srt.set", tc.params)
		wantControlError(t, err, airplayrpc.CodeBadRequest, tc.want)
	}

	// Without a config directory the toggle cannot persist, says so, and rolls
	// back the running output and in-memory config.
	noDir := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil)
	_, err := controlCall(t, noDir, "srt.set", `{"enabled":true}`)
	wantControlError(t, err, airplayrpc.CodeInternal, "save config")
	if port, _, _ := out.Status(); port != 0 {
		out.Stop()
		t.Fatalf("failed save left SRT running on port %d, want rollback to 0", port)
	}
	if cfg.SRTPort != 0 {
		t.Fatalf("failed save left cfg.SRTPort = %d, want 0", cfg.SRTPort)
	}
}

func TestSRTSnapshotURLUsesLANAddress(t *testing.T) {
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	api := newSRTAPI(nil, "", out, func() string { return "192.168.1.20" })
	if st := api.snapshot(); st.Enabled || st.URL != "" {
		t.Fatalf("stopped snapshot = %+v, want disabled without a URL", st)
	}
	port, err := out.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	st := api.snapshot()
	if !st.Enabled || st.Port != port || st.URL == "" {
		t.Fatalf("running snapshot = %+v, want enabled with a URL", st)
	}
	want := "srt://192.168.1.20:" + itoa(port)
	if st.URL != want {
		t.Fatalf("URL = %q, want %q", st.URL, want)
	}
}

// A listener pinned to one address is only reachable there, so the URL must
// not show the LAN address.
func TestSRTSnapshotURLUsesBindAddress(t *testing.T) {
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	api := newSRTAPI(nil, "", out, func() string { return "192.168.1.20" })
	for bind, host := range map[string]string{"127.0.0.1": "127.0.0.1", "0.0.0.0": "192.168.1.20"} {
		out.Stop()
		if err := out.Configure(srtOptions{BindAddress: bind}); err != nil {
			t.Fatalf("Configure %s: %v", bind, err)
		}
		port, err := out.Start(0)
		if err != nil {
			t.Fatalf("Start on %s: %v", bind, err)
		}
		if got, want := api.snapshot().URL, "srt://"+host+":"+itoa(port); got != want {
			t.Errorf("bound to %s: URL = %q, want %q", bind, got, want)
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// srt.set accepts a passphrase, caller limit and bind address, persists them
// (the passphrase protected at rest) and never echoes the passphrase back.
func TestSRTAPIStoresOptionsAndHidesPassphrase(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	info := protocol.NewDeviceInfo("鏡屏", "00:00:00:00:00:01")
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, withConfigDir(dir))

	const pass = "correct horse battery staple"
	body, err := controlCall(t, api, "srt.set", `{"enabled":true,"passphrase":"`+pass+`","maxClients":3,"bindAddress":"127.0.0.1"}`)
	if err != nil {
		t.Fatalf("enable with options: %v", err)
	}
	if strings.Contains(string(body), pass) {
		t.Fatalf("response leaked the passphrase: %s", body)
	}
	var st srtState
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("decode response: %v (%s)", err, body)
	}
	if !st.Enabled || !st.Encrypted || st.MaxClients != 3 || st.Port <= 0 {
		t.Fatalf("response = %+v, want enabled encrypted with maxClients 3", st)
	}
	if cfg.SRTPassphrase != pass || cfg.SRTMaxClients != 3 || cfg.SRTBindAddress != "127.0.0.1" {
		t.Fatalf("cfg options = %q %d %q", cfg.SRTPassphrase, cfg.SRTMaxClients, cfg.SRTBindAddress)
	}
	if got := out.Options(); got.Passphrase != pass || got.MaxClients != 3 || got.BindAddress != "127.0.0.1" {
		t.Fatalf("output options = %+v", got)
	}
	reloaded, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.SRTPassphrase != pass || reloaded.SRTMaxClients != 3 || reloaded.SRTBindAddress != "127.0.0.1" {
		t.Fatalf("persisted options = %q %d %q", reloaded.SRTPassphrase, reloaded.SRTMaxClients, reloaded.SRTBindAddress)
	}
	raw, err := os.ReadFile(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), pass) {
		t.Fatalf("config.json stores the SRT passphrase in plaintext:\n%s", raw)
	}
	// The state snapshot reports encryption without the passphrase.
	if snap := newSRTAPI(cfg, dir, out, nil).snapshot(); !snap.Encrypted || snap.MaxClients != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}

	// Clearing the passphrase keeps the output running unencrypted.
	body, err = controlCall(t, api, "srt.set", `{"enabled":true,"passphrase":""}`)
	if err != nil {
		t.Fatalf("clear passphrase: %v", err)
	}
	st = srtState{}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Encrypted {
		t.Fatalf("after clearing: %+v, want enabled and unencrypted", st)
	}
	if cfg.SRTPassphrase != "" || out.Options().Passphrase != "" {
		t.Fatalf("cleared passphrase still active: cfg %q opts %+v", cfg.SRTPassphrase, out.Options())
	}

	// Invalid options are rejected without changing the saved configuration.
	for _, params := range []string{
		`{"enabled":true,"passphrase":"short"}`,
		`{"enabled":true,"maxClients":-1}`,
		`{"enabled":true,"maxClients":65}`,
		`{"enabled":true,"bindAddress":"not-an-ip"}`,
		`{"enabled":true,"bindAddress":"fe80::1%eth0"}`,
	} {
		_, err := controlCall(t, api, "srt.set", params)
		wantControlError(t, err, airplayrpc.CodeBadRequest, "")
	}
	if cfg.SRTMaxClients != 3 || cfg.SRTBindAddress != "127.0.0.1" {
		t.Fatalf("rejected request changed config: %+v", cfg)
	}
}

// Constructing the API applies the persisted SRT options to the output before
// main starts it on the saved port.
func TestSRTAPIConfiguresOutputBeforeStart(t *testing.T) {
	cfg := &config.Config{SRTPort: 47822, SRTPassphrase: "persisted-passphrase", SRTMaxClients: 2, SRTBindAddress: "127.0.0.1"}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	_ = newSRTAPI(cfg, "", out, nil)
	want := srtOptions{Passphrase: "persisted-passphrase", MaxClients: 2, BindAddress: "127.0.0.1"}
	if got := out.Options(); got != want {
		t.Fatalf("options applied from config = %+v, want %+v", got, want)
	}
}

// Concurrent srt.set and audio.device requests must share one config lock so
// neither races on Config fields nor loses persisted writes.
func TestSRTAPIConcurrentWithAudioDevice(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	info := protocol.NewDeviceInfo("鏡屏", "00:00:00:00:00:01")
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, withConfigDir(dir))

	done := make(chan error, 2)
	go func() {
		for i := 0; i < 8; i++ {
			params := `{"enabled":false,"maxClients":4}`
			if i%2 == 1 {
				params = `{"enabled":false,"passphrase":"concurrent-pass-phrase"}`
			}
			if _, err := controlCall(t, api, "srt.set", params); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		for i := 0; i < 8; i++ {
			if _, err := controlCall(t, api, "audio.device", `{"name":""}`); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("concurrent config call failed: %v", err)
		}
	}
}
