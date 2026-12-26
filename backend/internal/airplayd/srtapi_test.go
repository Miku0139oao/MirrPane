package airplayd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

// srtLocalReq builds a loopback API request that passes the handler's host
// and origin checks.
func srtLocalReq(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "127.0.0.1:7000"
	req.RemoteAddr = "127.0.0.1:54321"
	return req
}

func TestSRTAPITogglesAndPersists(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	info := protocol.NewDeviceInfo("鏡屏", "00:00:00:00:00:01")
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, dir)

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, srtLocalReq(http.MethodPost, "/api/srt", body))
		return rec
	}

	rec := post(`{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable: status %d: %s", rec.Code, rec.Body.String())
	}
	var st srtState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode enable response: %v (%s)", err, rec.Body.String())
	}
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

	// /api/state reports the running output.
	stateRec := httptest.NewRecorder()
	h.ServeHTTP(stateRec, srtLocalReq(http.MethodGet, "/api/state", ""))
	var body map[string]any
	if err := json.Unmarshal(stateRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if int(body["srtPort"].(float64)) != st.Port {
		t.Fatalf("state srtPort = %v, want %d", body["srtPort"], st.Port)
	}

	rec = post(`{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable: status %d: %s", rec.Code, rec.Body.String())
	}
	st = srtState{}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode disable response: %v", err)
	}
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
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, t.TempDir())

	for _, tc := range []struct {
		method, body string
		want         int
	}{
		{http.MethodGet, "", http.StatusMethodNotAllowed},
		{http.MethodPost, `{}`, http.StatusBadRequest},
		{http.MethodPost, `{"enabled":true,"extra":1}`, http.StatusBadRequest},
		{http.MethodPost, `nope`, http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, srtLocalReq(tc.method, "/api/srt", tc.body))
		if rec.Code != tc.want {
			t.Fatalf("%s %q: status %d, want %d (%s)", tc.method, tc.body, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Without a config directory the toggle cannot persist and says so.
	noDir := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil)
	rec := httptest.NewRecorder()
	noDirReq := httptest.NewRequest(http.MethodPost, "/api/srt", strings.NewReader(`{"enabled":true}`))
	noDirReq.Host = "127.0.0.1:7000"
	noDirReq.RemoteAddr = "127.0.0.1:54321"
	noDir.ServeHTTP(rec, noDirReq)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("enable without a config dir: status %d, want 500", rec.Code)
	}
	if port, _, _ := out.Status(); port != 0 {
		// The start happened before the failed save; stop it so the test
		// leaves nothing running.
		out.Stop()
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

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// POST /api/srt accepts a passphrase, caller limit and bind address, persists
// them (the passphrase protected at rest) and never echoes the passphrase back.
func TestSRTAPIStoresOptionsAndHidesPassphrase(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load(dir, "鏡屏")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	out := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(out.Close)
	info := protocol.NewDeviceInfo("鏡屏", "00:00:00:00:00:01")
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, out, nil, dir)

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, srtLocalReq(http.MethodPost, "/api/srt", body))
		return rec
	}
	const pass = "correct horse battery staple"
	rec := post(`{"enabled":true,"passphrase":"` + pass + `","maxClients":3,"bindAddress":"127.0.0.1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable with options: %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), pass) {
		t.Fatalf("response leaked the passphrase: %s", rec.Body.String())
	}
	var st srtState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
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
	rec = post(`{"enabled":true,"passphrase":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear passphrase: %d: %s", rec.Code, rec.Body.String())
	}
	st = srtState{}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || st.Encrypted {
		t.Fatalf("after clearing: %+v, want enabled and unencrypted", st)
	}
	if cfg.SRTPassphrase != "" || out.Options().Passphrase != "" {
		t.Fatalf("cleared passphrase still active: cfg %q opts %+v", cfg.SRTPassphrase, out.Options())
	}

	// Invalid options are rejected without changing the saved configuration.
	for _, body := range []string{
		`{"enabled":true,"passphrase":"short"}`,
		`{"enabled":true,"maxClients":-1}`,
		`{"enabled":true,"maxClients":65}`,
		`{"enabled":true,"bindAddress":"not-an-ip"}`,
		`{"enabled":true,"bindAddress":"fe80::1%eth0"}`,
	} {
		rec = post(body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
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
