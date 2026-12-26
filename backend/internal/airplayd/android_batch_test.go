package airplayd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
)

// androidBatchAPI wires the Android control methods around a pipe-backed live
// session whose control messages the test can read back in order.
func androidBatchAPI(t *testing.T) (*androidManager, chan []byte, *controlAPI) {
	t.Helper()
	am, msgs := pipeAndroidSession(t)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)
	return am, msgs, api
}

func homeKeyMessages() [][]byte {
	// inject-keycode: [type:1][action:1][keycode:4][repeat:4][meta:4]
	down := []byte{0x00, 0x00, 0, 0, 0, keycodeHome, 0, 0, 0, 0, 0, 0, 0, 0}
	up := []byte{0x00, 0x01, 0, 0, 0, keycodeHome, 0, 0, 0, 0, 0, 0, 0, 0}
	return [][]byte{down, up}
}

// A batch request applies its events strictly in the order given, each one
// reaching the scrcpy control socket exactly as a single request would.
func TestAndroidInputBatchMethodAppliesEventsInOrder(t *testing.T) {
	_, msgs, api := androidBatchAPI(t)
	raw, err := controlCall(t, api, "android.input", `{"events":[{"kind":"home"},{"kind":"text","text":"hi"},{"kind":"back"}]}`)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != `{"ok":true}` {
		t.Fatalf("batch response = %q, want {\"ok\":true}", got)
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
// androidInput object at the top level, unknown fields still bad_request, and
// a controller error still conflict with the manager's own message.
func TestAndroidInputSingleEventFormatBackwardCompatible(t *testing.T) {
	_, msgs, api := androidBatchAPI(t)

	raw, err := controlCall(t, api, "android.input", `{"kind":"text","text":"hi"}`)
	if err != nil {
		t.Fatalf("single event: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != `{"ok":true}` {
		t.Fatalf("single event response = %q, want {\"ok\":true}", got)
	}
	if got, want := recvControl(t, msgs), []byte{0x01, 0, 0, 0, 2, 'h', 'i'}; !bytes.Equal(got, want) {
		t.Fatalf("single text message = %x, want %x", got, want)
	}

	_, err = controlCall(t, api, "android.input", `{"kind":"back","bogus":1}`)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "invalid request")
	_, err = controlCall(t, api, "android.input", `{"kind":"nope"}`)
	wantControlError(t, err, airplayrpc.CodeConflict, "未知的輸入類型")
}

// Malformed, empty, mixed and oversized batches are rejected with bad_request
// before any event reaches the session.
func TestAndroidInputBatchRejectsInvalidRequests(t *testing.T) {
	_, msgs, api := androidBatchAPI(t)

	tooMany := make([]string, maxAndroidInputBatch+1)
	for i := range tooMany {
		tooMany[i] = `{"kind":"home"}`
	}
	hugeText := strings.Repeat("a", maxAndroidInputParams+16)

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
			_, err := controlCall(t, api, "android.input", tc.body)
			wantControlError(t, err, airplayrpc.CodeBadRequest, tc.want)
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
	raw, err := controlCall(t, api, "android.input", `{"events":[`+strings.Join(maxBatch, ",")+`]}`)
	if err != nil {
		t.Fatalf("exactly %d events: %v", maxAndroidInputBatch, err)
	}
	if got := strings.TrimSpace(string(raw)); got != `{"ok":true}` {
		t.Fatalf("exactly %d events response = %q, want {\"ok\":true}", maxAndroidInputBatch, got)
	}
}

// A batch stops at the first event the controller rejects: earlier events stay
// applied, later ones never run, and the conflict names the failing position
// and keeps the controller's error text.
func TestAndroidInputBatchStopsAtFirstControllerError(t *testing.T) {
	_, msgs, api := androidBatchAPI(t)
	_, err := controlCall(t, api, "android.input", `{"events":[{"kind":"home"},{"kind":"touch","action":"warp"},{"kind":"home"}]}`)
	wantControlError(t, err, airplayrpc.CodeConflict, "第 2 個輸入事件失敗")
	if !strings.Contains(err.Error(), "未知的觸控動作") {
		t.Fatalf("error = %q, want the controller error", err)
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
// reports that instead of the method inventing its own error.
func TestAndroidInputBatchNeedsLiveSession(t *testing.T) {
	am := newAndroidManager(nil, nil, newRuntimeState(), nil, nil, nil, nil)
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", am, nil, nil, nil, nil)

	_, err := controlCall(t, api, "android.input", `{"events":[{"kind":"home"}]}`)
	wantControlError(t, err, airplayrpc.CodeConflict, "沒有進行中的 Android 工作階段")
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
	_, msgs, api := androidBatchAPI(t)
	raw, err := controlCall(t, api, "android.input", string(body))
	if err != nil {
		t.Fatalf("round-trip batch: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != `{"ok":true}` {
		t.Fatalf("round-trip batch response = %q, want {\"ok\":true}", got)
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
