package airplayd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
