package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A full input queue must never drop key-down/key-up events: only pointer
// moves are coalesced. Previously a 128-slot channel discarded the release
// event under backpressure and left a finger or key stuck on the phone.
func TestAndroidInputNeverDropsNonMoveEvents(t *testing.T) {
	var mu sync.Mutex
	var got []AndroidInput
	first := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events, err := decodeTestAndroidInputs(r.Body)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, in := range events {
			if in.Kind == "touch" && in.Action == "down" {
				once.Do(func() { close(first) })
				<-release
			}
			mu.Lock()
			got = append(got, in)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	a := androidRecordingApp(t, srv, false, false)
	a.forwardInput(AndroidInput{Kind: "touch", Action: "down", X: 1, Y: 1})
	<-first
	for i := 0; i < 140; i++ {
		a.forwardInput(AndroidInput{Kind: "key", Action: "down", Keycode: 67})
		a.forwardInput(AndroidInput{Kind: "key", Action: "up", Keycode: 67})
	}
	a.forwardInput(AndroidInput{Kind: "touch", Action: "up", X: 2, Y: 2})
	close(release)
	waitFor(t, "all 282 queued events", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 282
	})
	mu.Lock()
	defer mu.Unlock()
	if got[len(got)-1].Kind != "touch" || got[len(got)-1].Action != "up" {
		t.Fatalf("last event = %+v, want touch up", got[len(got)-1])
	}
}
