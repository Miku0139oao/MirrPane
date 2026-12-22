package airplayd

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
)

// Only a live AirPlay session preempts Android. StatusConnecting comes from
// unauthenticated /fp-setup and pair-setup probes (including abandoned pairing
// attempts), which must not end an Android mirror and its recording.
func TestHandleStatePreemptsAndroidOnlyWhenAirPlayIsLive(t *testing.T) {
	state := newRuntimeState()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	var cancels atomic.Int32
	am.mu.Lock()
	am.phase = androidLive
	am.cancel = func() { cancels.Add(1) }
	am.runDone = make(chan struct{})
	close(am.runDone)
	am.mu.Unlock()

	wiring := &receiverWiring{
		state:   state,
		android: am,
		running: func() *receiver.Receiver { return nil },
	}

	wiring.handleState(receiver.StatusConnecting, "fairplay setup")
	if cancels.Load() != 0 || am.Status().Phase != androidLive {
		t.Fatalf("an AirPlay probe stopped the Android session: cancels=%d phase=%q", cancels.Load(), am.Status().Phase)
	}
	if status, _, _, _ := state.snapshot(); status != receiver.StatusConnecting {
		t.Fatalf("state after connecting = %v", status)
	}

	wiring.handleState(receiver.StatusLive, "mirroring")
	if cancels.Load() != 1 || am.Status().Phase != androidIdle {
		t.Fatalf("a live AirPlay session did not preempt Android: cancels=%d phase=%q", cancels.Load(), am.Status().Phase)
	}
}

// POST /api/quit answers {"ok":true} and then signals the shutdown path the
// stop signal uses. It keeps the local-only protection of the rest of the API,
// refuses other methods, and is inert when the handler has no quit channel.
func TestAPIQuitSignalsShutdownAfterResponding(t *testing.T) {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	quit := make(chan struct{}, 1)
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, quit)

	post := func(handler http.Handler, remote, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/quit", nil)
		req.RemoteAddr, req.Host = remote, host
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(h, "192.168.1.20:1234", "127.0.0.1:54321"); rec.Code != http.StatusForbidden {
		t.Fatalf("remote quit = %d, want 403", rec.Code)
	}
	if rec := post(h, "127.0.0.1:1234", "evil.example:54321"); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign Host quit = %d, want 403", rec.Code)
	}
	select {
	case <-quit:
		t.Fatal("a refused quit request signaled shutdown")
	default:
	}

	get := httptest.NewRequest(http.MethodGet, "/api/quit", nil)
	get.RemoteAddr, get.Host = "127.0.0.1:1234", "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, get)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/quit = %d, want 405", rec.Code)
	}

	rec = post(h, "127.0.0.1:1234", "127.0.0.1:54321")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"ok":true}` || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("POST /api/quit = %d %q (%s)", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	select {
	case <-quit:
	case <-time.After(2 * time.Second):
		t.Fatal("POST /api/quit did not signal the shutdown path")
	}

	// Without a quit channel the endpoint still answers and does not panic.
	noQuit := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil)
	if rec := post(noQuit, "127.0.0.1:1234", "127.0.0.1:54321"); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/quit without a quit channel = %d, want 200", rec.Code)
	}
}
