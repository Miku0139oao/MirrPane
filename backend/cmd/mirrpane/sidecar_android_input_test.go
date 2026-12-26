package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// AndroidInputBatch posts the batch as {"events":[...]} to /api/android/input
// with the bearer token, and the serialized event objects keep the exact JSON
// keys of the single-event format.
func TestSidecarAndroidInputBatchSendsEventsArray(t *testing.T) {
	var mu sync.Mutex
	var method, path, ctype, auth string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		method, path = r.Method, r.URL.Path
		ctype, auth, body = r.Header.Get("Content-Type"), r.Header.Get("Authorization"), raw
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.baseURL = srv.URL
	s.token = sidecarTestToken
	s.mu.Unlock()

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
	if method != http.MethodPost || path != "/api/android/input" {
		t.Fatalf("request = %s %s, want POST /api/android/input", method, path)
	}
	if auth != "Bearer "+sidecarTestToken {
		t.Fatalf("Authorization = %q, want bearer token", auth)
	}
	if ctype != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ctype)
	}
	want := `{"events":[` +
		`{"kind":"touch","action":"down","x":10,"y":20,"pressure":0.5,"buttons":1},` +
		`{"kind":"touch","action":"move","x":11,"y":21},` +
		`{"kind":"touch","action":"up","x":11,"y":21}]}`
	if string(body) != want {
		t.Fatalf("batch body = %s\nwant          %s", body, want)
	}
}

// The single-event method keeps sending one bare event object, not a batch
// wrapper, so older receivers stay compatible.
func TestSidecarAndroidInputSingleStaysUnwrapped(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	s := NewSidecar(t.TempDir(), nil)
	s.mu.Lock()
	s.baseURL = srv.URL
	s.mu.Unlock()

	if err := s.AndroidInput(AndroidInput{Kind: "back"}); err != nil {
		t.Fatalf("AndroidInput: %v", err)
	}
	if want := `{"kind":"back"}`; string(body) != want {
		t.Fatalf("single body = %s, want %s", body, want)
	}
}

// Receiver refusals (no session, malformed batch) come back as the server's
// message; a sidecar with no receiver returns ErrNotRunning.
func TestSidecarAndroidInputBatchErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		msg    string
	}{
		{"controller refused", http.StatusConflict, "沒有進行中的 Android 工作階段"},
		{"invalid batch", http.StatusBadRequest, "invalid request: 'events' must not be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/android/input" || r.Method != http.MethodPost {
					http.NotFound(w, r)
					return
				}
				http.Error(w, tc.msg, tc.status)
			}))
			defer srv.Close()
			s := NewSidecar(t.TempDir(), nil)
			s.mu.Lock()
			s.baseURL = srv.URL
			s.mu.Unlock()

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
