package main

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// AndroidInputBatch sends the batch as {"events":[...]} params to the
// android.input method, and the serialized event objects keep the exact JSON
// keys of the single-event format.
func TestSidecarAndroidInputBatchSendsEventsArray(t *testing.T) {
	var mu sync.Mutex
	var method string
	var body []byte
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(m string, params json.RawMessage) (any, error) {
		mu.Lock()
		method, body = m, append([]byte(nil), params...)
		mu.Unlock()
		return map[string]bool{"ok": true}, nil
	})

	events := []AndroidInput{
		{Kind: "touch", Action: "down", X: 10, Y: 20, Pressure: 0.5, Buttons: 1},
		{Kind: "touch", Action: "move", X: 11, Y: 21},
		{Kind: "touch", Action: "up", X: 11, Y: 21},
	}
	if err := s.AndroidInputBatch(events); err != nil {
		t.Fatalf("AndroidInputBatch: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if method != "android.input" {
		t.Fatalf("method = %q, want android.input", method)
	}
	want := `{"events":[` +
		`{"kind":"touch","action":"down","x":10,"y":20,"pressure":0.5,"buttons":1},` +
		`{"kind":"touch","action":"move","x":11,"y":21},` +
		`{"kind":"touch","action":"up","x":11,"y":21}]}`
	if string(body) != want {
		t.Fatalf("batch params = %s\nwant          %s", body, want)
	}
}

// The single-event method keeps sending one bare event object, not a batch
// wrapper, so the receiver's single-event format stays compatible.
func TestSidecarAndroidInputSingleStaysUnwrapped(t *testing.T) {
	var body []byte
	s := NewSidecar(t.TempDir(), nil)
	attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
		body = append([]byte(nil), params...)
		return map[string]bool{"ok": true}, nil
	})

	if err := s.AndroidInput(AndroidInput{Kind: "back"}); err != nil {
		t.Fatalf("AndroidInput: %v", err)
	}
	if want := `{"kind":"back"}`; string(body) != want {
		t.Fatalf("single params = %s, want %s", body, want)
	}
}

// Receiver refusals (no session, malformed batch) come back as the server's
// message; a sidecar with no receiver returns ErrNotRunning.
func TestSidecarAndroidInputBatchErrors(t *testing.T) {
	cases := []struct {
		name string
		code string
		msg  string
	}{
		{"controller refused", airplayrpc.CodeConflict, "沒有進行中的 Android 工作階段"},
		{"invalid batch", airplayrpc.CodeBadRequest, "invalid request: 'events' must not be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSidecar(t.TempDir(), nil)
			attachFakeReceiver(t, s, func(method string, params json.RawMessage) (any, error) {
				if method != "android.input" {
					return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
				}
				return nil, airplayrpc.Errorf(tc.code, "%s", tc.msg)
			})

			err := s.AndroidInputBatch([]AndroidInput{{Kind: "home"}})
			if err == nil || err.Error() != tc.msg {
				t.Fatalf("err = %v, want %q", err, tc.msg)
			}
		})
	}

	t.Run("receiver not running", func(t *testing.T) {
		s := NewSidecar(t.TempDir(), nil)
		if err := s.AndroidInputBatch([]AndroidInput{{Kind: "home"}}); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("err = %v, want ErrNotRunning", err)
		}
	})
}
