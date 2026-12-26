package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A burst of pointer moves queued while a request is in flight reaches the
// receiver as the newest position only; scrolls and the release keep their
// order around it.
func TestAndroidInputCoalescesQueuedMoves(t *testing.T) {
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
			if in.Action == "down" {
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
	for i := 0; i < 10; i++ {
		a.forwardInput(AndroidInput{Kind: "touch", Action: "move", X: 10 + i, Y: 20 + i})
	}
	a.forwardInput(AndroidInput{Kind: "scroll", X: 5, Y: 5, DX: 1, DY: -1})
	a.forwardInput(AndroidInput{Kind: "touch", Action: "move", X: 30, Y: 40})
	a.forwardInput(AndroidInput{Kind: "touch", Action: "move", X: 31, Y: 41})
	a.forwardInput(AndroidInput{Kind: "touch", Action: "up", X: 31, Y: 41})
	close(release)

	waitFor(t, "the coalesced inputs", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 5
	})
	mu.Lock()
	defer mu.Unlock()
	want := []struct {
		kind, action string
		x            int
	}{
		{"touch", "down", 1},
		{"touch", "move", 19},
		{"scroll", "", 5},
		{"touch", "move", 31},
		{"touch", "up", 31},
	}
	if len(got) != len(want) {
		t.Fatalf("inputs = %+v, want %d messages", got, len(want))
	}
	for i, w := range want {
		if got[i].Kind != w.kind || got[i].Action != w.action || got[i].X != w.x {
			t.Fatalf("input %d = %+v, want %+v", i, got[i], w)
		}
	}
}
