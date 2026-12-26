package airplayd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

// androidBatchHandler wires the Android API around a pipe-backed live session
// whose control messages the test can read back in order.
func androidBatchHandler(t *testing.T) (*androidManager, chan []byte, http.Handler) {
	t.Helper()
	am, msgs := pipeAndroidSession(t)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)
	return am, msgs, h
}

func postAndroidInput(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/android/input", strings.NewReader(body))
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func homeKeyMessages() [][]byte {
	// inject-keycode: [type:1][action:1][keycode:4][repeat:4][meta:4]
	down := []byte{0x00, 0x00, 0, 0, 0, keycodeHome, 0, 0, 0, 0, 0, 0, 0, 0}
	up := []byte{0x00, 0x01, 0, 0, 0, keycodeHome, 0, 0, 0, 0, 0, 0, 0, 0}
	return [][]byte{down, up}
}

// A batch request applies its events strictly in the order given, each one
// reaching the scrcpy control socket exactly as a single request would.
func TestAndroidInputBatchEndpointAppliesEventsInOrder(t *testing.T) {
	_, msgs, h := androidBatchHandler(t)
	rec := postAndroidInput(t, h, `{"events":[{"kind":"home"},{"kind":"text","text":"hi"},{"kind":"back"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch = %d: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); body != `{"ok":true}` {
		t.Fatalf("batch response = %q, want {\"ok\":true}", body)
	}
	want := append(homeKeyMessages(),
		[]byte{0x01, 0, 0, 0, 2, 'h', 'i'}, // inject-text "hi"
		[]byte{0x04, 0x00},                 // back-or-screen-on down
		[]byte{0x04, 0x01},                 // back-or-screen-on up
	)
	for i, w := range want {
		if got := recvControl(t, msgs); !bytes.Equal(got, w) {
			t.Fatalf("message %d = %x, want %x", i, got, w)
		}
	}
	select {
	case extra := <-msgs:
		t.Fatalf("unexpected extra control message %x", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

// The original single-event body format keeps working unchanged: one
// androidInput object at the top level, unknown fields still 400, and a
// controller error still 409 with the manager's own message.
func TestAndroidInputSingleEventFormatBackwardCompatible(t *testing.T) {
	_, msgs, h := androidBatchHandler(t)

	rec := postAndroidInput(t, h, `{"kind":"text","text":"hi"}`)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("single event = %d %q", rec.Code, rec.Body.String())
	}
	if got, want := recvControl(t, msgs), []byte{0x01, 0, 0, 0, 2, 'h', 'i'}; !bytes.Equal(got, want) {
		t.Fatalf("single text message = %x, want %x", got, want)
	}

	if rec := postAndroidInput(t, h, `{"kind":"back","bogus":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("single event with unknown field = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if rec := postAndroidInput(t, h, `{"kind":"nope"}`); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "未知的輸入類型") {
		t.Fatalf("single unknown kind = %d %s, want 409 with the controller error", rec.Code, rec.Body.String())
	}
}

// Malformed, empty, mixed and oversized batches are rejected with 400 before
// any event reaches the session.
func TestAndroidInputBatchRejectsInvalidRequests(t *testing.T) {
	_, msgs, h := androidBatchHandler(t)

	tooMany := make([]string, maxAndroidInputBatch+1)
	for i := range tooMany {
		tooMany[i] = `{"kind":"home"}`
	}
	hugeText := strings.Repeat("a", maxAndroidInputBody+16)

	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty events", `{"events":[]}`, "must not be empty"},
		{"null events", `{"events":null}`, "must not be empty"},
		{"events wrong type", `{"events":"back"}`, "invalid request"},
		{"events not an array", `{"events":{"kind":"back"}}`, "invalid request"},
		{"oversized batch", `{"events":[` + strings.Join(tooMany, ",") + `]}`, fmt.Sprintf("一次最多送出 %d 個輸入事件", maxAndroidInputBatch)},
		{"unknown field in event", `{"events":[{"kind":"home"},{"kind":"back","bogus":true}]}`, "event 2"},
		{"wrong field type in event", `{"events":[{"kind":"touch","x":"left"}]}`, "event 1"},
		{"mixed top-level event and events", `{"kind":"back","events":[{"kind":"home"}]}`, "cannot be combined"},
		{"trailing data", `{"events":[{"kind":"home"}]} extra`, "invalid request"},
		{"unknown top-level field", `{"events":[{"kind":"home"}],"bogus":1}`, "invalid request"},
		{"oversized body", `{"events":[{"kind":"text","text":"` + hugeText + `"}]}`, "invalid request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postAndroidInput(t, h, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("body = %q, want it to contain %q", rec.Body.String(), tc.want)
			}
		})
	}

	// Nothing invalid reached the control socket.
	select {
	case msg := <-msgs:
		t.Fatalf("a rejected batch wrote a control message: %x", msg)
	case <-time.After(50 * time.Millisecond):
	}

	// The size limit itself is allowed: 64 events apply in order and succeed.
	// Empty paste is a no-op on the wire, so the whole batch fits the pipe.
	maxBatch := make([]string, maxAndroidInputBatch)
	for i := range maxBatch {
		maxBatch[i] = `{"kind":"paste","text":""}`
	}
	rec := postAndroidInput(t, h, `{"events":[`+strings.Join(maxBatch, ",")+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("exactly %d events = %d %s, want 200", maxAndroidInputBatch, rec.Code, rec.Body.String())
	}
}

// A batch stops at the first event the controller rejects: earlier events stay
// applied, later ones never run, and the 409 names the failing position and
// keeps the controller's error text.
func TestAndroidInputBatchStopsAtFirstControllerError(t *testing.T) {
	_, msgs, h := androidBatchHandler(t)
	rec := postAndroidInput(t, h, `{"events":[{"kind":"home"},{"kind":"touch","action":"warp"},{"kind":"home"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("batch with failing event = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "第 2 個輸入事件失敗") || !strings.Contains(body, "未知的觸控動作") {
		t.Fatalf("error body = %q, want failing index and controller error", body)
	}
	for i, w := range homeKeyMessages() {
		if got := recvControl(t, msgs); !bytes.Equal(got, w) {
			t.Fatalf("message %d = %x, want %x", i, got, w)
		}
	}
	// The event after the failure must not have been sent.
	select {
	case extra := <-msgs:
		t.Fatalf("batch continued past its first error: %x", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

// A batch needs a live session just like a single event; the first event
// reports that instead of the handler inventing its own error.
func TestAndroidInputBatchNeedsLiveSession(t *testing.T) {
	am := newAndroidManager(nil, nil, newRuntimeState(), nil, nil, nil, nil)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)

	rec := postAndroidInput(t, h, `{"events":[{"kind":"home"}]}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "沒有進行中的 Android 工作階段") {
		t.Fatalf("batch without session = %d %q, want 409 session error", rec.Code, rec.Body.String())
	}
	if err := am.InputBatch([]androidInput{{Kind: "home"}}); err == nil || !strings.Contains(err.Error(), "第 1 個輸入事件失敗") {
		t.Fatalf("InputBatch without session = %v, want first-event error", err)
	}
	if err := am.InputBatch(nil); err != nil {
		t.Fatalf("empty InputBatch = %v, want nil", err)
	}
}

// The batch format is also decodable from the sidecar's payload shape: both
// sides agree on {"events":[...]} with the same per-event JSON keys as the
// single-event format.
func TestAndroidInputBatchJSONRoundTrip(t *testing.T) {
	events := []androidInput{
		{Kind: "key", Action: "down", Keycode: 67, Repeat: 2, Meta: 1},
		{Kind: "key", Action: "up", Keycode: 67},
		{Kind: "home"},
	}
	body, err := json.Marshal(map[string]any{"events": events})
	if err != nil {
		t.Fatal(err)
	}
	_, msgs, h := androidBatchHandler(t)
	rec := postAndroidInput(t, h, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("round-trip batch = %d %s", rec.Code, rec.Body.String())
	}
	// The round-tripped fields reach the wire: keycode, repeat and meta are
	// big-endian after the type and action bytes.
	first := recvControl(t, msgs)
	if len(first) != 14 || first[0] != 0x00 || first[1] != 0x00 {
		t.Fatalf("first key down = %x, want a 14-byte inject-keycode down", first)
	}
	if kc := binary.BigEndian.Uint32(first[2:6]); kc != 67 {
		t.Fatalf("key down keycode = %d, want 67", kc)
	}
	if repeat := binary.BigEndian.Uint32(first[6:10]); repeat != 2 {
		t.Fatalf("key down repeat = %d, want 2", repeat)
	}
	if meta := binary.BigEndian.Uint32(first[10:14]); meta != 1 {
		t.Fatalf("key down meta = %d, want 1", meta)
	}
	second := recvControl(t, msgs)
	if len(second) != 14 || second[0] != 0x00 || second[1] != 0x01 {
		t.Fatalf("key up = %x, want a 14-byte inject-keycode up", second)
	}
	if kc := binary.BigEndian.Uint32(second[2:6]); kc != 67 {
		t.Fatalf("key up keycode = %d, want 67", kc)
	}
	for i, w := range homeKeyMessages() {
		if got := recvControl(t, msgs); !bytes.Equal(got, w) {
			t.Fatalf("home message %d = %x, want %x", i, got, w)
		}
	}
}
