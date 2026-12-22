package airplayd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
)

// An Android session owns the display while AirPlay is idle: /api/state
// reports the phone as the live source so the UI needs no second state model.
func TestAndroidLiveStateOverridesIdleAPI(t *testing.T) {
	state := newRuntimeState()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	am.phase = androidLive
	am.device = "Pixel 9"
	am.serial = "R58M12345"
	am.width, am.height = 1080, 2400

	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", am, nil, nil, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d %s", rec.Code, rec.Body.String())
	}
	var body apiState
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Source != "android" || body.Status != "live" || body.Sender != "Pixel 9" ||
		body.Width != 1080 || body.Height != 2400 {
		t.Fatalf("android live state not exposed: %+v", body)
	}
	if body.Android == nil || body.Android.Phase != androidLive || body.Android.Serial != "R58M12345" {
		t.Fatalf("android object missing: %+v", body.Android)
	}

	// An AirPlay session outranks the Android object.
	state.set(receiver.StatusLive, "")
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	h.ServeHTTP(rec, req)
	body = apiState{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Source != "" || body.Sender == "Pixel 9" {
		t.Fatalf("android object overrode a live AirPlay session: %+v", body)
	}
}

// An AirPlay probe (StatusConnecting) does not take the display from a live
// Android session: the UI keeps showing the phone until AirPlay is actually
// live, which is also when handleState preempts Android.
func TestAndroidLiveStateSurvivesAirPlayProbe(t *testing.T) {
	state := newRuntimeState()
	state.set(receiver.StatusConnecting, "fairplay setup")
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	am.phase = androidLive
	am.device = "Pixel 9"
	am.serial = "R58M12345"
	am.width, am.height = 1080, 2400

	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", am, nil, nil, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("state = %d %s", rec.Code, rec.Body.String())
	}
	var body apiState
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Source != "android" || body.Status != "live" || body.Sender != "Pixel 9" ||
		body.Width != 1080 || body.Height != 2400 {
		t.Fatalf("an AirPlay probe hid the Android session: %+v", body)
	}
}

func TestAndroidConnectRefusedWhileAirPlayLive(t *testing.T) {
	state := newRuntimeState()
	state.set(receiver.StatusLive, "")
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	if err := am.Connect("R58M12345", scrcpy.Options{}); err == nil {
		t.Fatal("connect was accepted during an AirPlay session")
	}
	if am.Active() {
		t.Fatal("a refused connect left the manager active")
	}
}

func TestAndroidDisplayOffStateAndEndpoint(t *testing.T) {
	state := newRuntimeState()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	am.phase = androidLive
	am.serial = "R58M12345"
	am.displayOff = true

	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", am, nil, nil, nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body apiState
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Android == nil || !body.Android.DisplayOff {
		t.Fatalf("display-off state not exposed: %+v", body.Android)
	}
	// Pin the wire name itself: a renamed tag would round-trip green through
	// apiState but break the sidecar, which decodes the literal key.
	if !strings.Contains(rec.Body.String(), `"displayOff":true`) {
		t.Fatalf("/api/state does not carry displayOff:true: %s", rec.Body.String())
	}

	// Without a live scrcpy session the receiver refuses the toggle instead
	// of pretending the panel changed.
	req = httptest.NewRequest(http.MethodPost, "/api/android/display", strings.NewReader(`{"on":false}`))
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("display toggle without a session = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	// The field is required, so a malformed body cannot blank the panel.
	req = httptest.NewRequest(http.MethodPost, "/api/android/display", strings.NewReader(`{}`))
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("display toggle without 'on' = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Wrong verb: the guard answers 405 and never touches the panel.
	req = httptest.NewRequest(http.MethodGet, "/api/android/display", nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET display = %d, want 405", rec.Code)
	}
}

// pipeAndroidSession builds a live-looking manager around a real session over
// net.Pipe, with a drainer that records every control message the client
// writes. Sessions built this way exercise the actual wire bytes.
func pipeAndroidSession(t *testing.T) (*androidManager, chan []byte) {
	t.Helper()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, newRuntimeState(), nil, nil, nil, nil)
	vClient, vServer := net.Pipe()
	cClient, cServer := net.Pipe()
	sess := scrcpy.NewSessionWithConns(vClient, cClient, scrcpy.Info{
		DeviceName: "TestDevice", Codec: "h264", Width: 1080, Height: 1920,
	})
	t.Cleanup(func() {
		_ = sess.Close()
		_ = vServer.Close()
		_ = cServer.Close()
	})
	am.mu.Lock()
	am.phase = androidLive
	am.sess = sess
	am.serial = "R58M12345"
	am.mu.Unlock()

	// The drainer frames messages by their type byte: display power and
	// back-or-screen-on are two bytes, an injected key event is fourteen.
	msgs := make(chan []byte, 8)
	go func() {
		defer close(msgs)
		for {
			var head [1]byte
			if _, err := io.ReadFull(cServer, head[:]); err != nil {
				return
			}
			size := 14
			if head[0] == 0x0a || head[0] == 0x04 {
				size = 2
			}
			buf := make([]byte, size)
			buf[0] = head[0]
			if _, err := io.ReadFull(cServer, buf[1:]); err != nil {
				return
			}
			msgs <- buf
		}
	}()
	return am, msgs
}

func recvControl(t *testing.T, msgs <-chan []byte) []byte {
	t.Helper()
	select {
	case msg, ok := <-msgs:
		if !ok {
			t.Fatal("the control socket closed before the expected message")
		}
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("no control message arrived within 5s")
		return nil
	}
}

// The display endpoint must forward the requested polarity, put the right
// bytes on the control socket, and report the resulting state. The demo-mode
// UI test never reaches any of this.
func TestAndroidDisplayToggleAppliesPolarityAndState(t *testing.T) {
	am, msgs := pipeAndroidSession(t)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)

	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/android/display", strings.NewReader(body))
		req.Host = "127.0.0.1:54321"
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := post(`{"on":false}`); rec.Code != http.StatusOK {
		t.Fatalf("display off = %d: %s", rec.Code, rec.Body.String())
	}
	if msg := recvControl(t, msgs); !bytes.Equal(msg, []byte{0x0a, 0x00}) {
		t.Fatalf("display off wrote %x, want 0a00", msg)
	}
	if st := am.Status(); !st.DisplayOff {
		t.Fatalf("display off did not reach the reported state: %+v", st)
	}

	if rec := post(`{"on":true}`); rec.Code != http.StatusOK {
		t.Fatalf("display on = %d: %s", rec.Code, rec.Body.String())
	}
	if msg := recvControl(t, msgs); !bytes.Equal(msg, []byte{0x0a, 0x01}) {
		t.Fatalf("display on wrote %x, want 0a01", msg)
	}
	if st := am.Status(); st.DisplayOff {
		t.Fatalf("display on did not clear the reported state: %+v", st)
	}
}

// While the panel is blanked, Back must inject a plain BACK keycode so the
// phone does not treat it as BACK_OR_SCREEN_ON and press POWER over the
// blanked panel; with the panel on the wake-capable message stays.
func TestAndroidBackWhileDisplayOffInjectsRawBack(t *testing.T) {
	am, msgs := pipeAndroidSession(t)
	am.mu.Lock()
	am.displayOff = true
	am.mu.Unlock()

	if err := am.Input(androidInput{Kind: "back"}); err != nil {
		t.Fatalf("back with the panel off: %v", err)
	}
	down := recvControl(t, msgs)
	if len(down) != 14 || down[0] != 0x00 || down[1] != 0x00 {
		t.Fatalf("panel-off back down = %x, want an inject-keycode key-down", down)
	}
	if kc := binary.BigEndian.Uint32(down[2:6]); kc != 4 {
		t.Fatalf("panel-off back keycode = %d, want 4 (KEYCODE_BACK)", kc)
	}
	if up := recvControl(t, msgs); len(up) != 14 || up[0] != 0x00 || up[1] != 0x01 {
		t.Fatalf("panel-off back up = %x, want an inject-keycode key-up", up)
	}

	am.mu.Lock()
	am.displayOff = false
	am.mu.Unlock()
	if err := am.Input(androidInput{Kind: "back"}); err != nil {
		t.Fatalf("back with the panel on: %v", err)
	}
	if msg := recvControl(t, msgs); !bytes.Equal(msg, []byte{0x04, 0x00}) {
		t.Fatalf("panel-on back down = %x, want back-or-screen-on 0400", msg)
	}
	if msg := recvControl(t, msgs); !bytes.Equal(msg, []byte{0x04, 0x01}) {
		t.Fatalf("panel-on back up = %x, want back-or-screen-on 0401", msg)
	}
}

// Ending a session must clear the display-off advertisement, both when the
// stream ends on its own (clear) and when the user disconnects (Stop).
func TestAndroidDisplayOffResetsWhenSessionEnds(t *testing.T) {
	state := newRuntimeState()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)

	am.phase = androidLive
	am.gen = 1
	am.displayOff = true
	am.clear(1)
	if st := am.Status(); st.DisplayOff || st.Phase != androidIdle {
		t.Fatalf("clear left the display state behind: %+v", st)
	}

	am.phase = androidLive
	am.displayOff = true
	am.Stop()
	if st := am.Status(); st.DisplayOff || st.Phase != androidIdle {
		t.Fatalf("Stop left the display state behind: %+v", st)
	}
}

func TestAndroidInputValidators(t *testing.T) {
	for _, serial := range []string{"R58M12345", "192.168.1.7:5555", "emulator-5554"} {
		if err := validAndroidSerial(serial); err != nil {
			t.Fatalf("serial %q rejected: %v", serial, err)
		}
	}
	for _, serial := range []string{"", "-s evil", "has space", "x;rm", string([]byte{0x7f})} {
		if err := validAndroidSerial(serial); err == nil {
			t.Fatalf("serial %q accepted", serial)
		}
	}
	for _, address := range []string{"192.168.1.7:5555", "host.local:37000"} {
		if err := validAndroidAddress(address); err != nil {
			t.Fatalf("address %q rejected: %v", address, err)
		}
	}
	for _, address := range []string{"", "192.168.1.7", "-h:1", "a b:12", "host:-1", "host:999999"} {
		if err := validAndroidAddress(address); err == nil {
			t.Fatalf("address %q accepted", address)
		}
	}
}

func TestAndroidInputNeedsLiveSession(t *testing.T) {
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, newRuntimeState(), nil, nil, nil, nil)
	if err := am.Input(androidInput{Kind: "back"}); err == nil {
		t.Fatal("input reached a session that does not exist")
	}
}

func TestPCM16LEConversion(t *testing.T) {
	got := pcm16le([]byte{0x34, 0x12, 0xfe, 0xff, 0x00, 0x80})
	want := []int16{0x1234, -2, -32768}
	if len(got) != len(want) {
		t.Fatalf("samples = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d = %d, want %d", i, got[i], want[i])
		}
	}
}

// A stream that ends on its own must leave phase=error and errMsg in place so
// /api/state reports the failure; Stop moves the generation on and clears it.
func TestAndroidNaturalEndKeepsErrorPhase(t *testing.T) {
	state := newRuntimeState()
	am := newAndroidManager(log.New(io.Discard, "", 0), nil, state, nil, nil, nil, nil)
	am.mu.Lock()
	am.gen = 7
	am.phase = androidLive
	am.sess = &scrcpy.Session{}
	am.serial = "R58M12345"
	am.width, am.height = 1080, 2400
	am.audio = true
	am.displayOff = true
	am.mu.Unlock()

	const reason = "Android \u4e32\u6d41\u7d50\u675f\uff1aEOF"
	am.fail(7, errors.New(reason))
	am.finish(7, true)
	st := am.Status()
	if st.Phase != androidError || st.Error != reason {
		t.Fatalf("natural end did not keep the failure state: %+v", st)
	}
	if st.DisplayOff || st.Width != 0 || st.Height != 0 || st.Audio {
		t.Fatalf("natural end left session fields behind: %+v", st)
	}
	if am.Active() {
		t.Fatal("a failed Android session still reports itself active")
	}
	am.mu.Lock()
	leftover := am.sess
	am.mu.Unlock()
	if leftover != nil {
		t.Fatal("finish left the closed session attached")
	}

	// A newer generation (Stop or a new Connect) is not clobbered by a
	// stale run finishing late.
	am.mu.Lock()
	am.gen = 8
	am.phase = androidConnecting
	am.errMsg = ""
	am.mu.Unlock()
	am.finish(7, false)
	if st := am.Status(); st.Phase != androidConnecting {
		t.Fatalf("a stale generation's finish overwrote the current state: %+v", st)
	}
}
