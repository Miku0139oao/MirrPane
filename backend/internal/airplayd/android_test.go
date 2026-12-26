package airplayd

import (
	"bytes"
	"context"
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
	"unicode/utf8"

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
	// back-or-screen-on are two bytes, an injected key event is fourteen,
	// inject-text carries a 4-byte length and SET_CLIPBOARD a 13-byte header
	// (sequence, paste, length) before its payload.
	msgs := make(chan []byte, 8)
	go func() {
		defer close(msgs)
		readRest := func(buf []byte, start int) bool {
			if _, err := io.ReadFull(cServer, buf[start:]); err != nil {
				return false
			}
			return true
		}
		for {
			var head [1]byte
			if _, err := io.ReadFull(cServer, head[:]); err != nil {
				return
			}
			var buf []byte
			switch head[0] {
			case 0x0a, 0x04: // display power, back-or-screen-on
				buf = make([]byte, 2)
				buf[0] = head[0]
				if !readRest(buf, 1) {
					return
				}
			case 0x01: // inject-text: [type][len:4][text]
				buf = make([]byte, 5)
				buf[0] = head[0]
				if !readRest(buf, 1) {
					return
				}
				n := binary.BigEndian.Uint32(buf[1:5])
				payload := make([]byte, n)
				if _, err := io.ReadFull(cServer, payload); err != nil {
					return
				}
				buf = append(buf, payload...)
			case 0x09: // set-clipboard: [type][seq:8][paste:1][len:4][text]
				buf = make([]byte, 14)
				buf[0] = head[0]
				if !readRest(buf, 1) {
					return
				}
				n := binary.BigEndian.Uint32(buf[10:14])
				payload := make([]byte, n)
				if _, err := io.ReadFull(cServer, payload); err != nil {
					return
				}
				buf = append(buf, payload...)
			default: // inject-keycode: 14 bytes
				buf = make([]byte, 14)
				buf[0] = head[0]
				if !readRest(buf, 1) {
					return
				}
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
	for _, serial := range []string{
		"R58M12345", "192.168.1.7:5555", "emulator-5554", "fe80::1:5555",
		"[fe80::1]:5555", "[fe80::1%wlan0]:5555", "[2001:db8::1]:37000",
	} {
		if err := validAndroidSerial(serial); err != nil {
			t.Fatalf("serial %q rejected: %v", serial, err)
		}
	}
	for _, serial := range []string{
		"", "-s evil", "has space", "x;rm", string([]byte{0x7f}),
		"[fe80::1]:5555\x00", "[fe80::1%]:5555", "[host]:5555",
		strings.Repeat("a", 129),
	} {
		if err := validAndroidSerial(serial); err == nil {
			t.Fatalf("serial %q accepted", serial)
		}
	}
	for _, address := range []string{
		"192.168.1.7:5555", "host.local:37000",
		"[fe80::1]:5555", "[fe80::1%wlan0]:5555", "[2001:db8::1]:37000", "[::1]:5555",
	} {
		if err := validAndroidAddress(address); err != nil {
			t.Fatalf("address %q rejected: %v", address, err)
		}
	}
	for _, address := range []string{
		"", "192.168.1.7", "-h:1", "a b:12", "host:-1", "host:999999",
		"fe80::1:5555", "[fe80::1]", "[fe80::1%]:5555", "[fe80::1%wa n0]:5555",
		"[host]:5555", "[192.168.1.7]:5555", "host:0", " host:1", "host:1\n",
		"host:1\x00", "host:+1", "[fe80::1%wlan0]:-1",
	} {
		if err := validAndroidAddress(address); err == nil {
			t.Fatalf("address %q accepted", address)
		}
	}
}

// IPv6 wireless endpoints are normalized to their bracketed host:port form,
// while hostnames and IPv4 literals pass through unchanged.
func TestAndroidNormalizeAddress(t *testing.T) {
	cases := map[string]string{
		"192.168.1.7:5555":     "192.168.1.7:5555",
		"host.local:37000":     "host.local:37000",
		"[fe80::1]:5555":       "[fe80::1]:5555",
		"[fe80::1%wlan0]:5555": "[fe80::1%wlan0]:5555",
		"[2001:db8::1]:37000":  "[2001:db8::1]:37000",
	}
	for in, want := range cases {
		got, err := normalizeAndroidAddress(in)
		if err != nil || got != want {
			t.Errorf("normalizeAndroidAddress(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	if _, err := normalizeAndroidAddress("host:70000"); err == nil || !strings.Contains(err.Error(), "1 到 65535") {
		t.Fatalf("bad port error = %v, want the port range hint", err)
	}
	if _, err := normalizeAndroidAddress("fe80::1:5555"); err == nil || !strings.Contains(err.Error(), "IP:連接埠") {
		t.Fatalf("unbracketed IPv6 error = %v, want the address format hint", err)
	}
}

// The text input kinds reach the scrcpy controller: "text" injects UTF-8
// limited to 300 bytes, "paste"/"clipboard" send SET_CLIPBOARD with paste=true
// limited to the protocol maximum.
func TestAndroidInputTextAndPasteWireFormat(t *testing.T) {
	am, msgs := pipeAndroidSession(t)

	if err := am.Input(androidInput{Kind: "text", Text: "hello"}); err != nil {
		t.Fatalf("text input: %v", err)
	}
	got := recvControl(t, msgs)
	want := append([]byte{0x01, 0, 0, 0, 5}, []byte("hello")...)
	if !bytes.Equal(got, want) {
		t.Fatalf("text message = %x, want %x", got, want)
	}

	// Inject-text is capped at 300 bytes and cut on a UTF-8 boundary.
	long := strings.Repeat("a", 299) + "é" + "tail"
	if err := am.Input(androidInput{Kind: "text", Text: long}); err != nil {
		t.Fatalf("long text input: %v", err)
	}
	got = recvControl(t, msgs)
	if got[0] != 0x01 {
		t.Fatalf("long text type = %d, want 1", got[0])
	}
	if n := binary.BigEndian.Uint32(got[1:5]); n != 299 {
		t.Fatalf("long text length = %d, want 299", n)
	}
	if len(got) != 5+299 || !utf8.Valid(got[5:]) {
		t.Fatalf("long text message length = %d (valid UTF-8 %v)", len(got), utf8.Valid(got[5:]))
	}

	// paste sets the device clipboard and asks the focused field to paste it.
	if err := am.Input(androidInput{Kind: "paste", Text: "hi"}); err != nil {
		t.Fatalf("paste input: %v", err)
	}
	got = recvControl(t, msgs)
	want = []byte{0x09, 0, 0, 0, 0, 0, 0, 0, 1, 1, 0, 0, 0, 2, 'h', 'i'}
	if !bytes.Equal(got, want) {
		t.Fatalf("paste message = %x, want %x", got, want)
	}

	// "clipboard" is an alias for paste and advances the sequence number.
	if err := am.Input(androidInput{Kind: "clipboard", Text: "世界"}); err != nil {
		t.Fatalf("clipboard input: %v", err)
	}
	got = recvControl(t, msgs)
	if got[0] != 0x09 || got[9] != 1 {
		t.Fatalf("clipboard message type/paste = %d/%d, want 9/1", got[0], got[9])
	}
	if seq := binary.BigEndian.Uint64(got[1:9]); seq != 2 {
		t.Fatalf("clipboard sequence = %d, want 2", seq)
	}
	if n := binary.BigEndian.Uint32(got[10:14]); n != 6 || string(got[14:]) != "世界" {
		t.Fatalf("clipboard payload = %d bytes %q, want 6 bytes 世界", n, got[14:])
	}

	// Oversized clipboard text is truncated at a UTF-8 boundary to the
	// protocol maximum (SC_CONTROL_MSG_MAX_SIZE - 14 header bytes).
	const maxClipboardText = (1 << 18) - 14
	huge := strings.Repeat("a", maxClipboardText-1) + "é" + "tail"
	if err := am.Input(androidInput{Kind: "paste", Text: huge}); err != nil {
		t.Fatalf("huge paste input: %v", err)
	}
	got = recvControl(t, msgs)
	if n := binary.BigEndian.Uint32(got[10:14]); int(n) != maxClipboardText-1 {
		t.Fatalf("huge clipboard length = %d, want %d", n, maxClipboardText-1)
	}
	if len(got) != 14+maxClipboardText-1 || !utf8.Valid(got[14:]) {
		t.Fatalf("huge clipboard message length = %d (valid UTF-8 %v)", len(got), utf8.Valid(got[14:]))
	}

	// Empty paste sends nothing and does not consume a sequence number.
	if err := am.Input(androidInput{Kind: "paste", Text: ""}); err != nil {
		t.Fatalf("empty paste input: %v", err)
	}
	if err := am.Input(androidInput{Kind: "text", Text: "x"}); err != nil {
		t.Fatalf("text after empty paste: %v", err)
	}
	got = recvControl(t, msgs)
	if got[0] != 0x01 {
		t.Fatalf("empty paste wrote a control message: %x", got)
	}
}

// fakeAudioWaiter lets tests drive runAudio's wait/ready/error paths without
// an adb device.
type fakeAudioWaiter struct {
	done    chan struct{}
	info    scrcpy.AudioInfo
	ok      bool
	err     error
	packets chan scrcpy.AudioPacket
}

func (f *fakeAudioWaiter) AudioWait(ctx context.Context) (scrcpy.AudioInfo, bool, error) {
	select {
	case <-f.done:
		return f.info, f.ok, f.err
	case <-ctx.Done():
		return scrcpy.AudioInfo{}, false, ctx.Err()
	}
}

func (f *fakeAudioWaiter) ReadAudio(ctx context.Context) (scrcpy.AudioPacket, error) {
	select {
	case pkt, ok := <-f.packets:
		if !ok {
			return scrcpy.AudioPacket{}, io.EOF
		}
		return pkt, nil
	case <-ctx.Done():
		return scrcpy.AudioPacket{}, ctx.Err()
	}
}

// The asynchronous audio header result updates the manager's audio-ready
// status, and unusable or cancelled audio leaves the session marked without
// sound.
func TestAndroidRunAudioPublishesStatus(t *testing.T) {
	newManager := func(gen uint64, phase string) *androidManager {
		am := newAndroidManager(log.New(io.Discard, "", 0), nil, newRuntimeState(), nil, nil, nil, nil)
		am.mu.Lock()
		am.gen = gen
		am.phase = phase
		am.mu.Unlock()
		return am
	}

	t.Run("ready sets audio", func(t *testing.T) {
		am := newManager(4, androidLive)
		fake := &fakeAudioWaiter{done: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		finished := make(chan struct{})
		go func() { am.runAudio(ctx, 4, fake); close(finished) }()
		time.Sleep(30 * time.Millisecond)
		if am.Status().Audio {
			t.Fatal("audio reported ready before the header resolved")
		}
		fake.info = scrcpy.AudioInfo{Codec: "raw", SampleRate: 48000, Channels: 2}
		fake.ok = true
		close(fake.done)
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("runAudio did not return after audio became ready")
		}
		if !am.Status().Audio {
			t.Fatal("audio-ready was not published")
		}
	})

	t.Run("device has no audio", func(t *testing.T) {
		am := newManager(5, androidLive)
		fake := &fakeAudioWaiter{done: make(chan struct{})}
		finished := make(chan struct{})
		go func() { am.runAudio(context.Background(), 5, fake); close(finished) }()
		close(fake.done)
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("runAudio did not return")
		}
		if am.Status().Audio {
			t.Fatal("audio reported although the device provided none")
		}
	})

	t.Run("audio header error", func(t *testing.T) {
		am := newManager(6, androidLive)
		fake := &fakeAudioWaiter{done: make(chan struct{}), err: errors.New("scrcpy: audio header: unexpected audio codec")}
		finished := make(chan struct{})
		go func() { am.runAudio(context.Background(), 6, fake); close(finished) }()
		close(fake.done)
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("runAudio did not return")
		}
		if am.Status().Audio {
			t.Fatal("audio reported despite a header error")
		}
	})

	t.Run("cancelled while waiting", func(t *testing.T) {
		am := newManager(7, androidLive)
		fake := &fakeAudioWaiter{done: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		finished := make(chan struct{})
		go func() { am.runAudio(ctx, 7, fake); close(finished) }()
		time.Sleep(20 * time.Millisecond)
		cancel()
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("runAudio ignored cancellation")
		}
		if am.Status().Audio {
			t.Fatal("audio reported after cancellation")
		}
	})

	t.Run("stale generation", func(t *testing.T) {
		am := newManager(9, androidLive)
		fake := &fakeAudioWaiter{done: make(chan struct{}), ok: true, info: scrcpy.AudioInfo{Codec: "raw", SampleRate: 48000, Channels: 2}}
		close(fake.done)
		am.runAudio(context.Background(), 8, fake)
		if am.Status().Audio {
			t.Fatal("stale runAudio published audio into a newer generation")
		}
	})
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
